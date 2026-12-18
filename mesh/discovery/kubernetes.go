package discovery

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

const (
	// #nosec G101 -- well-known Kubernetes projected service-account token path, not a secret
	defaultK8sTokenPath     = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	defaultK8sCAPath        = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	defaultK8sNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

// KubernetesOptions configures lightweight in-cluster EndpointSlice discovery
// using standard net/http without heavy client-go dependencies.
type KubernetesOptions struct {
	APIServer       string // Optional; defaults to https://$KUBERNETES_SERVICE_HOST:$KUBERNETES_SERVICE_PORT
	Namespace       string // Optional; defaults to mounted serviceaccount namespace or "default"
	Service         string // Optional Kubernetes Service name (selects kubernetes.io/service-name=<service>)
	LabelSelector   string // Optional raw label selector override
	PortName        string // Optional EndpointSlice port name
	Port            int    // Fallback port number when PortName is absent or unmatched
	Region          string // Local region tag stamped onto discovered peers
	RefreshInterval time.Duration
	RequestTimeout  time.Duration
	Token           string       // Optional bearer token override (defaults to SA token file)
	TokenPath       string       // Optional projected SA token file path override (defaults to mounted SA token)
	HTTPClient      *http.Client // Optional custom HTTP client (for tests or custom TLS)
	Logger          *zerolog.Logger
}

// KubernetesDiscoverer polls Kubernetes discovery.k8s.io/v1 EndpointSlices
// over HTTPS using the pod's mounted service account credentials.
type KubernetesDiscoverer struct {
	opts          KubernetesOptions
	client        *http.Client
	explicitToken string
	tokenPath     string
	hub           subscriberHub

	tokenMu     sync.Mutex
	cachedToken string

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func NewKubernetesDiscoverer(opts KubernetesOptions) (*KubernetesDiscoverer, error) {
	if opts.Namespace == "" {
		if b, err := os.ReadFile(defaultK8sNamespacePath); err == nil {
			opts.Namespace = strings.TrimSpace(string(b))
		}
		if opts.Namespace == "" {
			opts.Namespace = "default"
		}
	}
	if opts.LabelSelector == "" && opts.Service != "" {
		opts.LabelSelector = "kubernetes.io/service-name=" + opts.Service
	}
	if opts.LabelSelector == "" {
		return nil, fmt.Errorf("kubernetes discovery requires service or labelSelector")
	}
	if opts.APIServer == "" {
		host := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST"))
		port := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_PORT"))
		if host != "" && port != "" {
			opts.APIServer = "https://" + net.JoinHostPort(host, port)
		} else {
			opts.APIServer = "https://kubernetes.default.svc"
		}
	}
	opts.APIServer = strings.TrimRight(opts.APIServer, "/")
	if opts.Port <= 0 && opts.PortName == "" {
		opts.Port = 4090
	}
	if opts.RefreshInterval <= 0 {
		opts.RefreshInterval = 5 * time.Second
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 3 * time.Second
	}

	explicitToken := strings.TrimSpace(opts.Token)
	tokenPath := strings.TrimSpace(opts.TokenPath)
	if explicitToken == "" && tokenPath == "" {
		tokenPath = defaultK8sTokenPath
	}
	var cachedToken string
	if explicitToken == "" && tokenPath != "" {
		// #nosec G304 -- configured Kubernetes serviceaccount token file path
		if b, err := os.ReadFile(tokenPath); err == nil {
			cachedToken = strings.TrimSpace(string(b))
		}
	}

	client := opts.HTTPClient
	if client == nil {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if caPEM, err := os.ReadFile(defaultK8sCAPath); err == nil && len(caPEM) > 0 {
			pool := x509.NewCertPool()
			if pool.AppendCertsFromPEM(caPEM) {
				tlsCfg.RootCAs = pool
			}
		}
		client = &http.Client{
			Timeout: opts.RequestTimeout,
			Transport: &http.Transport{
				TLSClientConfig: tlsCfg,
			},
		}
	}

	return &KubernetesDiscoverer{
		opts:          opts,
		client:        client,
		explicitToken: explicitToken,
		tokenPath:     tokenPath,
		cachedToken:   cachedToken,
	}, nil
}

// currentToken returns the explicit token override if configured, or reloads
// the mounted Kubernetes projected service-account token file so rotation works
// transparently on long-running pods.
func (k *KubernetesDiscoverer) currentToken() string {
	if k.explicitToken != "" {
		return k.explicitToken
	}
	if k.tokenPath == "" {
		return ""
	}
	// #nosec G304 -- configured Kubernetes serviceaccount token file path
	if b, err := os.ReadFile(k.tokenPath); err == nil {
		tok := strings.TrimSpace(string(b))
		if tok != "" {
			k.tokenMu.Lock()
			k.cachedToken = tok
			k.tokenMu.Unlock()
			return tok
		}
	}
	k.tokenMu.Lock()
	tok := k.cachedToken
	k.tokenMu.Unlock()
	return tok
}

func (k *KubernetesDiscoverer) Start(ctx context.Context) error {
	k.mu.Lock()
	if k.cancel != nil {
		k.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	k.cancel = cancel
	k.done = done
	k.mu.Unlock()

	_ = k.refresh(runCtx)

	go func() {
		defer close(done)
		ticker := time.NewTicker(k.opts.RefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				_ = k.refresh(runCtx)
			}
		}
	}()
	return nil
}

type k8sEndpointSliceList struct {
	Items []k8sEndpointSlice `json:"items"`
}

type k8sEndpointSlice struct {
	Ports     []k8sEndpointPort `json:"ports"`
	Endpoints []k8sEndpoint     `json:"endpoints"`
}

type k8sEndpointPort struct {
	Name string `json:"name"`
	Port int32  `json:"port"`
}

type k8sEndpoint struct {
	Addresses  []string                `json:"addresses"`
	Conditions *k8sEndpointConditions  `json:"conditions"`
	Zone       string                  `json:"zone"`
	TargetRef  *k8sEndpointTargetRef   `json:"targetRef"`
}

type k8sEndpointConditions struct {
	Ready   *bool `json:"ready"`
	Serving *bool `json:"serving"`
}

type k8sEndpointTargetRef struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

func (k *KubernetesDiscoverer) refresh(ctx context.Context) error {
	rctx, cancel := context.WithTimeout(ctx, k.opts.RequestTimeout)
	defer cancel()

	endpointURL := fmt.Sprintf(
		"%s/apis/discovery.k8s.io/v1/namespaces/%s/endpointslices?labelSelector=%s",
		k.opts.APIServer,
		url.PathEscape(k.opts.Namespace),
		url.QueryEscape(k.opts.LabelSelector),
	)
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, endpointURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if tok := k.currentToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := k.client.Do(req)
	if err != nil {
		if k.opts.Logger != nil {
			k.opts.Logger.Debug().Err(err).Msg("kubernetes endpointslice discovery request failed")
		}
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		err := fmt.Errorf("kubernetes endpointslice status %d", resp.StatusCode)
		if k.opts.Logger != nil {
			k.opts.Logger.Debug().Err(err).Msg("kubernetes endpointslice discovery non-200 status")
		}
		return err
	}

	var list k8sEndpointSliceList
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list); err != nil {
		return err
	}

	var peers []Peer
	for _, slice := range list.Items {
		port := k.resolvePort(slice.Ports)
		if port <= 0 {
			continue
		}
		portStr := strconv.Itoa(port)
		for _, ep := range slice.Endpoints {
			if !endpointReady(ep.Conditions) {
				continue
			}
			for _, addrIP := range ep.Addresses {
				addrIP = strings.TrimSpace(addrIP)
				if addrIP == "" {
					continue
				}
				addr := net.JoinHostPort(addrIP, portStr)
				id := addr
				if ep.TargetRef != nil && strings.TrimSpace(ep.TargetRef.Name) != "" {
					id = strings.TrimSpace(ep.TargetRef.Name)
				}
				peers = append(peers, Peer{
					ID:     id,
					Addr:   addr,
					Region: k.opts.Region,
					Zone:   strings.TrimSpace(ep.Zone),
					Ready:  true,
				})
			}
		}
	}
	k.hub.set(peers)
	return nil
}

func (k *KubernetesDiscoverer) resolvePort(ports []k8sEndpointPort) int {
	if k.opts.PortName != "" {
		for _, p := range ports {
			if p.Name == k.opts.PortName && p.Port > 0 {
				return int(p.Port)
			}
		}
		// Never fall back to an unrelated port when a named mesh port was
		// requested (could disclose mesh bearer credentials to a non-eRPC
		// listener). Honor only an explicitly configured numeric fallback.
		if k.opts.Port > 0 {
			return k.opts.Port
		}
		return 0
	}
	if k.opts.Port > 0 {
		return k.opts.Port
	}
	if len(ports) > 0 && ports[0].Port > 0 {
		return int(ports[0].Port)
	}
	return 0
}

func endpointReady(c *k8sEndpointConditions) bool {
	if c == nil {
		return true
	}
	if c.Ready != nil {
		return *c.Ready
	}
	if c.Serving != nil {
		return *c.Serving
	}
	return true
}

func (k *KubernetesDiscoverer) Peers() []Peer {
	return k.hub.get()
}

func (k *KubernetesDiscoverer) Subscribe() (<-chan []Peer, func()) {
	return k.hub.subscribe()
}

func (k *KubernetesDiscoverer) Close() error {
	k.mu.Lock()
	cancel := k.cancel
	done := k.done
	k.cancel = nil
	k.done = nil
	k.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	k.hub.closeAll()
	return nil
}
