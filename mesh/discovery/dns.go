package discovery

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// DNSResolver abstracts Go's net.Resolver for deterministic unit testing.
type DNSResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
	LookupSRV(ctx context.Context, service, proto, name string) (cname string, addrs []*net.SRV, err error)
}

// DNSOptions configures the DNS peer discovery driver.
type DNSOptions struct {
	Hostname        string
	Port            int
	RecordType      string // "a" (default, A/AAAA) or "srv"
	Region          string
	RefreshInterval time.Duration
	LookupTimeout   time.Duration
	Resolver        DNSResolver // optional; defaults to net.DefaultResolver
	Logger          *zerolog.Logger
}

// DNSDiscoverer resolves peers via periodic DNS A/AAAA or SRV queries.
// Works natively with Kubernetes headless Services, AWS Cloud Map, Consul DNS,
// Nomad, Fly internal DNS, and Docker Compose DNS.
type DNSDiscoverer struct {
	opts     DNSOptions
	resolver DNSResolver
	hub      subscriberHub

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func NewDNSDiscoverer(opts DNSOptions) (*DNSDiscoverer, error) {
	opts.Hostname = strings.TrimSpace(opts.Hostname)
	if opts.Hostname == "" {
		return nil, fmt.Errorf("dns discovery requires hostname")
	}
	opts.RecordType = strings.ToLower(strings.TrimSpace(opts.RecordType))
	if opts.RecordType == "" {
		opts.RecordType = "a"
	}
	if opts.RecordType != "a" && opts.RecordType != "srv" {
		return nil, fmt.Errorf("dns discovery recordType must be 'a' or 'srv', got %q", opts.RecordType)
	}
	if opts.RecordType == "a" && opts.Port <= 0 {
		opts.Port = 4090
	}
	if opts.RefreshInterval <= 0 {
		opts.RefreshInterval = 5 * time.Second
	}
	if opts.LookupTimeout <= 0 {
		opts.LookupTimeout = 3 * time.Second
	}
	res := opts.Resolver
	if res == nil {
		res = net.DefaultResolver
	}
	return &DNSDiscoverer{
		opts:     opts,
		resolver: res,
	}, nil
}

func (d *DNSDiscoverer) Start(ctx context.Context) error {
	d.mu.Lock()
	if d.cancel != nil {
		d.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	d.cancel = cancel
	d.done = done
	d.mu.Unlock()

	// Perform an immediate best-effort lookup before returning so initial peer
	// lists are populated quickly; transient DNS errors do not block startup.
	_ = d.refresh(runCtx)

	go func() {
		defer close(done)
		ticker := time.NewTicker(d.opts.RefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				_ = d.refresh(runCtx)
			}
		}
	}()
	return nil
}

func (d *DNSDiscoverer) refresh(ctx context.Context) error {
	lctx, cancel := context.WithTimeout(ctx, d.opts.LookupTimeout)
	defer cancel()

	var peers []Peer
	switch d.opts.RecordType {
	case "srv":
		_, srvs, err := d.resolver.LookupSRV(lctx, "", "", d.opts.Hostname)
		if err != nil {
			if d.opts.Logger != nil {
				d.opts.Logger.Debug().Err(err).Str("hostname", d.opts.Hostname).Msg("dns srv peer lookup failed")
			}
			return err
		}
		for _, srv := range srvs {
			target := strings.TrimSuffix(strings.TrimSpace(srv.Target), ".")
			if target == "" {
				continue
			}
			port := int(srv.Port)
			if port <= 0 {
				port = d.opts.Port
			}
			if port <= 0 {
				continue
			}
			addr := net.JoinHostPort(target, strconv.Itoa(port))
			peers = append(peers, Peer{
				ID:     addr,
				Addr:   addr,
				Region: d.opts.Region,
				Ready:  true,
			})
		}
	default:
		ips, err := d.resolver.LookupIPAddr(lctx, d.opts.Hostname)
		if err != nil {
			if d.opts.Logger != nil {
				d.opts.Logger.Debug().Err(err).Str("hostname", d.opts.Hostname).Msg("dns a/aaaa peer lookup failed")
			}
			return err
		}
		portStr := strconv.Itoa(d.opts.Port)
		for _, ip := range ips {
			if ip.IP == nil {
				continue
			}
			addr := net.JoinHostPort(ip.IP.String(), portStr)
			peers = append(peers, Peer{
				ID:     addr,
				Addr:   addr,
				Region: d.opts.Region,
				Ready:  true,
			})
		}
	}

	d.hub.set(peers)
	return nil
}

func (d *DNSDiscoverer) Peers() []Peer {
	return d.hub.get()
}

func (d *DNSDiscoverer) Subscribe() (<-chan []Peer, func()) {
	return d.hub.subscribe()
}

func (d *DNSDiscoverer) Close() error {
	d.mu.Lock()
	cancel := d.cancel
	done := d.done
	d.cancel = nil
	d.done = nil
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	d.hub.closeAll()
	return nil
}
