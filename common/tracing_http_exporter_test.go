package common

import (
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	_ "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/stats"
)

// Every endpoint form the config accepts must reach the receiver; the
// documented "http://host:port" form and the HTTP default once exported
// nothing (erpc/erpc#1276).
func TestTracingHTTPExporter_EndpointForms(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "")

	var mu sync.Mutex
	var paths []string
	var encodings []string
	var decodedBytes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body, err = io.ReadAll(gr)
			_ = gr.Close()
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		} else {
			body, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		encodings = append(encodings, r.Header.Get("Content-Encoding"))
		decodedBytes = append(decodedBytes, len(body))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	hostPort := strings.TrimPrefix(srv.URL, "http://")

	cases := []struct {
		endpoint string
		wantPath string
	}{
		{hostPort, "/v1/traces"},
		{srv.URL, "/v1/traces"},
		{srv.URL + "/", "/v1/traces"},
		{srv.URL + "/otlp/v1/traces", "/otlp/v1/traces"},
	}
	for _, tc := range cases {
		t.Run(tc.endpoint, func(t *testing.T) {
			mu.Lock()
			paths = nil
			encodings = nil
			decodedBytes = nil
			mu.Unlock()

			ctx := context.Background()
			exp, err := createTracingHTTPExporter(ctx, &TracingConfig{Endpoint: tc.endpoint})
			require.NoError(t, err)
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
			_, span := tp.Tracer("test").Start(ctx, "op")
			span.End()
			require.NoError(t, tp.Shutdown(ctx))

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []string{tc.wantPath}, paths)
			require.Equal(t, []string{"gzip"}, encodings)
			require.Len(t, decodedBytes, 1)
			require.Greater(t, decodedBytes[0], 0)
		})
	}

	for _, bad := range []string{"ftp://x:1", "http://", "http://x:1"} {
		cfg := &TracingConfig{Endpoint: bad}
		if bad == "http://x:1" {
			cfg.TLS = &TLSConfig{Enabled: true}
		}
		_, err := createTracingHTTPExporter(context.Background(), cfg)
		require.Error(t, err, bad)
	}
}

type recordingGRPCTraceServer struct {
	coltracepb.UnimplementedTraceServiceServer
	mu    sync.Mutex
	spans int
}

func (s *recordingGRPCTraceServer) Export(_ context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	s.mu.Lock()
	for _, rs := range req.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			s.spans += len(ss.GetSpans())
		}
	}
	s.mu.Unlock()
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

type payloadStatsHandler struct {
	mu              sync.Mutex
	compressions    []string
	rawBytes        int
	compressedBytes int
}

func (h *payloadStatsHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (h *payloadStatsHandler) HandleRPC(_ context.Context, s stats.RPCStats) {
	switch ev := s.(type) {
	case *stats.InHeader:
		h.mu.Lock()
		h.compressions = append(h.compressions, ev.Compression)
		h.mu.Unlock()
	case *stats.InPayload:
		h.mu.Lock()
		h.rawBytes += ev.Length
		h.compressedBytes += ev.CompressedLength
		h.mu.Unlock()
	}
}

func (h *payloadStatsHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (h *payloadStatsHandler) HandleConn(_ context.Context, _ stats.ConnStats) {}

func TestTracingHTTPExporter_CompressionEnvPrecedence(t *testing.T) {
	cases := []struct {
		name         string
		genericEnv   string
		tracesEnv    string
		wantEncoding string
	}{
		{name: "default gzip", wantEncoding: "gzip"},
		{name: "generic none", genericEnv: "none", wantEncoding: ""},
		{name: "traces none overrides generic gzip", genericEnv: "gzip", tracesEnv: "none", wantEncoding: ""},
		{name: "traces gzip overrides generic none", genericEnv: "none", tracesEnv: "gzip", wantEncoding: "gzip"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", tc.genericEnv)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", tc.tracesEnv)

			var mu sync.Mutex
			var encodings []string
			var decodedBytes int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body []byte
				if r.Header.Get("Content-Encoding") == "gzip" {
					gr, err := gzip.NewReader(r.Body)
					if err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					body, err = io.ReadAll(gr)
					_ = gr.Close()
					if err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
				} else {
					body, _ = io.ReadAll(r.Body)
				}
				mu.Lock()
				encodings = append(encodings, r.Header.Get("Content-Encoding"))
				decodedBytes += len(body)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			ctx := context.Background()
			exp, err := createTracingHTTPExporter(ctx, &TracingConfig{Endpoint: srv.URL})
			require.NoError(t, err)
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
			_, span := tp.Tracer("test").Start(ctx, "op")
			span.End()
			require.NoError(t, tp.Shutdown(ctx))

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []string{tc.wantEncoding}, encodings)
			require.Greater(t, decodedBytes, 0)
		})
	}
}

func TestTracingGRPCExporter_CompressionEnvPrecedence(t *testing.T) {
	cases := []struct {
		name            string
		genericEnv      string
		tracesEnv       string
		wantCompression string
	}{
		{name: "default gzip", wantCompression: "gzip"},
		{name: "generic none", genericEnv: "none", wantCompression: ""},
		{name: "traces none overrides generic gzip", genericEnv: "gzip", tracesEnv: "none", wantCompression: ""},
		{name: "traces gzip overrides generic none", genericEnv: "none", tracesEnv: "gzip", wantCompression: "gzip"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", tc.genericEnv)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", tc.tracesEnv)

			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = lis.Close() }()

			rec := &recordingGRPCTraceServer{}
			stat := &payloadStatsHandler{}
			grpcSrv := grpc.NewServer(grpc.StatsHandler(stat))
			coltracepb.RegisterTraceServiceServer(grpcSrv, rec)
			go func() { _ = grpcSrv.Serve(lis) }()
			defer grpcSrv.Stop()

			ctx := context.Background()
			exp, err := createTracingGRPCExporter(ctx, &TracingConfig{Endpoint: lis.Addr().String()})
			require.NoError(t, err)
			tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
			tr := tp.Tracer("test")
			for i := 0; i < 20; i++ {
				_, span := tr.Start(ctx, "jsonrpc.eth_getLogs")
				span.SetAttributes(
					attribute.String("network.id", "evm:1"),
					attribute.String("rpc.method", "eth_getLogs"),
					attribute.String("upstream.id", "primary-archive-node-us-east-1"),
				)
				span.End()
			}
			require.NoError(t, tp.Shutdown(ctx))

			rec.mu.Lock()
			require.Equal(t, 20, rec.spans)
			rec.mu.Unlock()

			stat.mu.Lock()
			defer stat.mu.Unlock()
			require.Equal(t, []string{tc.wantCompression}, stat.compressions)
			require.Greater(t, stat.rawBytes, 1000)
			if tc.wantCompression == "gzip" {
				require.Greater(t, stat.compressedBytes, 0)
				require.Less(t, stat.compressedBytes, stat.rawBytes, "expected gzip payload smaller than raw protobuf (%d vs %d)", stat.compressedBytes, stat.rawBytes)
			} else {
				require.Equal(t, stat.rawBytes, stat.compressedBytes)
			}
		})
	}
}
