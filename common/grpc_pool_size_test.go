package common

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestGrpcConnectorConfig_Validate_PoolSize(t *testing.T) {
	t.Run("zero (unset) is valid", func(t *testing.T) {
		require.NoError(t, (&GrpcConnectorConfig{PoolSize: 0}).Validate())
	})
	t.Run("positive is valid", func(t *testing.T) {
		require.NoError(t, (&GrpcConnectorConfig{PoolSize: 8}).Validate())
	})
	t.Run("max boundary is valid", func(t *testing.T) {
		require.NoError(t, (&GrpcConnectorConfig{PoolSize: MaxGrpcConnPoolSize}).Validate())
	})
	t.Run("negative is rejected", func(t *testing.T) {
		err := (&GrpcConnectorConfig{PoolSize: -1}).Validate()
		require.ErrorContains(t, err, "must not be negative")
		require.ErrorContains(t, err, "database.*.connector.grpc.poolSize")
	})
	t.Run("above max is rejected", func(t *testing.T) {
		err := (&GrpcConnectorConfig{PoolSize: MaxGrpcConnPoolSize + 1}).Validate()
		require.ErrorContains(t, err, "must be <=")
	})
}

func TestGrpcConnectorConfig_Validate_GetHeaders(t *testing.T) {
	t.Run("valid lowercase metadata passes", func(t *testing.T) {
		require.NoError(t, (&GrpcConnectorConfig{
			GetHeaders: map[string]string{"x-read-tier": "memory-only", "x_tag.1": "hot"},
		}).Validate())
	})
	t.Run("empty key is rejected", func(t *testing.T) {
		err := (&GrpcConnectorConfig{GetHeaders: map[string]string{"": "v"}}).Validate()
		require.ErrorContains(t, err, "empty header key")
	})
	t.Run("uppercase key is rejected", func(t *testing.T) {
		err := (&GrpcConnectorConfig{GetHeaders: map[string]string{"X-Read-Tier": "memory-only"}}).Validate()
		require.ErrorContains(t, err, "lowercase ASCII")
	})
	t.Run("pseudo-header key is rejected", func(t *testing.T) {
		err := (&GrpcConnectorConfig{GetHeaders: map[string]string{":authority": "bad"}}).Validate()
		require.ErrorContains(t, err, "must not start with ':'")
	})
	t.Run("non-printable value is rejected for non-bin key", func(t *testing.T) {
		err := (&GrpcConnectorConfig{GetHeaders: map[string]string{"x-read-tier": "hot\nonly"}}).Validate()
		require.ErrorContains(t, err, "printable ASCII")
	})
}

func TestGrpcUpstreamConfig_Validate_PoolSize(t *testing.T) {
	t.Run("zero (unset) is valid", func(t *testing.T) {
		require.NoError(t, (&GrpcUpstreamConfig{PoolSize: 0}).Validate(""))
	})
	t.Run("positive is valid", func(t *testing.T) {
		require.NoError(t, (&GrpcUpstreamConfig{PoolSize: 16}).Validate(""))
	})
	t.Run("negative is rejected with upstream scope", func(t *testing.T) {
		err := (&GrpcUpstreamConfig{PoolSize: -5}).Validate("")
		require.ErrorContains(t, err, "must not be negative")
		require.ErrorContains(t, err, "upstream.*.grpc.poolSize")
	})
	t.Run("above max is rejected", func(t *testing.T) {
		require.ErrorContains(t,
			(&GrpcUpstreamConfig{PoolSize: MaxGrpcConnPoolSize + 1}).Validate(""), "must be <=")
	})
}

// TestConnectorConfig_Validate_PropagatesGrpcPoolSize proves the connector-level
// Validate() actually dispatches into the gRPC sub-config (i.e. the hook is
// wired), not just that GrpcConnectorConfig.Validate() exists.
func TestConnectorConfig_Validate_PropagatesGrpcPoolSize(t *testing.T) {
	cfg := &ConnectorConfig{
		Id:     "edge-cache",
		Driver: DriverGrpc,
		Grpc:   &GrpcConnectorConfig{PoolSize: -1},
	}
	require.ErrorContains(t, cfg.Validate(), "must not be negative")

	cfg.Grpc.PoolSize = 8
	require.NoError(t, cfg.Validate())
}

// TestUpstreamConfig_Validate_PropagatesGrpcPoolSize proves the upstream-level
// Validate() dispatches into the gRPC sub-config.
func TestUpstreamConfig_Validate_PropagatesGrpcPoolSize(t *testing.T) {
	cfg := &UpstreamConfig{
		Id:       "gcs-edge",
		Endpoint: "grpc://example.internal:50051",
		Grpc:     &GrpcUpstreamConfig{PoolSize: -1},
	}
	require.ErrorContains(t, cfg.Validate(&Config{}, false), "must not be negative")

	cfg.Grpc.PoolSize = 16
	require.NoError(t, cfg.Validate(&Config{}, false))
}

// The health Watch stream skips client interceptors, so it never carries the
// mount path; a health check on a mounted endpoint would probe the root.
func TestGrpcHealthCheckRejectsMountedEndpoint(t *testing.T) {
	ups := &UpstreamConfig{
		Id:       "boost",
		Endpoint: "grpcs://edge.example.com/boost",
		Grpc:     &GrpcUpstreamConfig{HealthCheckService: "bds"},
	}
	require.ErrorContains(t, ups.Validate(&Config{}, false), "upstream.*.grpc.healthCheckService")

	ups.Grpc.HealthCheckService = ""
	require.NoError(t, ups.Validate(&Config{}, false))

	ups.Endpoint = "grpcs://edge.example.com/"
	ups.Grpc.HealthCheckService = "bds"
	require.NoError(t, ups.Validate(&Config{}, false))

	conn := &GrpcConnectorConfig{
		Servers:            []string{"grpc://a:50051", "grpc://b:50051/boost"},
		HealthCheckService: "bds",
	}
	require.ErrorContains(t, conn.Validate(), "database.*.connector.grpc.healthCheckService")
}

// TestGrpcUpstreamConfig_Copy_PreservesPoolSize guards the upstream-config copy
// path (used when materializing per-upstream configs) against dropping the knob.
func TestGrpcUpstreamConfig_Copy_PreservesPoolSize(t *testing.T) {
	orig := &GrpcUpstreamConfig{
		Headers:       map[string]string{"authorization": "Bearer x"},
		PoolSize:      9,
		ForwardUserId: true,
	}
	cp := orig.Copy()
	require.Equal(t, 9, cp.PoolSize)
	require.True(t, cp.ForwardUserId)

	// Mutating the copy must not affect the original (deep copy of headers,
	// independent PoolSize and ForwardUserId values).
	cp.PoolSize = 1
	cp.ForwardUserId = false
	cp.Headers["authorization"] = "Bearer y"
	require.Equal(t, 9, orig.PoolSize)
	require.True(t, orig.ForwardUserId)
	require.Equal(t, "Bearer x", orig.Headers["authorization"])
}

func TestGrpcConnectorConfig_PoolSize_YAMLRoundTrip(t *testing.T) {
	t.Run("parses poolSize, forwardUserId, and getHeaders from yaml", func(t *testing.T) {
		var cfg GrpcConnectorConfig
		require.NoError(t, yaml.Unmarshal([]byte("poolSize: 12\nforwardUserId: true\ngetHeaders:\n  x-read-tier: memory-only\n"), &cfg))
		require.Equal(t, 12, cfg.PoolSize)
		require.True(t, cfg.ForwardUserId)
		require.Equal(t, map[string]string{"x-read-tier": "memory-only"}, cfg.GetHeaders)
	})
	t.Run("omitempty drops zero poolSize, false forwardUserId, and empty getHeaders", func(t *testing.T) {
		out, err := yaml.Marshal(GrpcConnectorConfig{})
		require.NoError(t, err)
		require.NotContains(t, string(out), "poolSize")
		require.NotContains(t, string(out), "forwardUserId")
		require.NotContains(t, string(out), "getHeaders")
	})
	t.Run("marshals non-zero poolSize, true forwardUserId, and non-empty getHeaders", func(t *testing.T) {
		out, err := yaml.Marshal(GrpcConnectorConfig{
			PoolSize:      12,
			ForwardUserId: true,
			GetHeaders:    map[string]string{"x-read-tier": "memory-only"},
		})
		require.NoError(t, err)
		require.Contains(t, string(out), "poolSize: 12")
		require.Contains(t, string(out), "forwardUserId: true")
		require.Contains(t, string(out), "getHeaders:")
		require.Contains(t, string(out), "x-read-tier: memory-only")
	})
}

func TestGrpcUpstreamConfig_PoolSize_YAMLRoundTrip(t *testing.T) {
	var cfg GrpcUpstreamConfig
	require.NoError(t, yaml.Unmarshal([]byte("poolSize: 9\nforwardUserId: true\n"), &cfg))
	require.Equal(t, 9, cfg.PoolSize)
	require.True(t, cfg.ForwardUserId)

	out, err := yaml.Marshal(GrpcUpstreamConfig{})
	require.NoError(t, err)
	require.False(t, strings.Contains(string(out), "poolSize"),
		"zero poolSize must be omitted, got: %q", string(out))
	require.False(t, strings.Contains(string(out), "forwardUserId"),
		"false forwardUserId must be omitted, got: %q", string(out))
}
