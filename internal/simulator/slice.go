package simulator

import (
	"fmt"
	"slices"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
)

// Slice narrows a full production config to the one network the simulator
// drives. Network is a network id such as "evm:56". Providers names the
// provider ids to turn into plain upstreams for that network: whether a
// vendor serves a chain is answered by the vendor's API at runtime, so the
// caller pins the set production really runs instead of the simulator
// calling vendor APIs.
type Slice struct {
	Network   string   `yaml:"network"`
	Providers []string `yaml:"providers"`
}

// Apply cuts cfg down to one project, one network, the upstreams of that
// network and the pinned providers' upstreams. It also drops everything that
// reaches outside the process with a credential (cache and shared-state
// connectors, the rate limiter store, admin, metrics, tracing, and the
// credit allowances whose keys read vendor billing APIs), so every RPC call
// reaches only the loopback hub. Without an allowance, credit-aware policies
// take their no-allowance order, as they do when a vendor's usage API fails.
func (s *Slice) Apply(cfg *common.Config) error {
	var (
		project *common.ProjectConfig
		network *common.NetworkConfig
	)
	for _, p := range cfg.Projects {
		for _, n := range p.Networks {
			n.Architecture = architectureOf(n)
			if n.NetworkId() == s.Network {
				project, network = p, n
				break
			}
		}
		if project != nil {
			break
		}
	}
	if project == nil {
		return fmt.Errorf("simulator: network %s not found in config", s.Network)
	}

	upstreams := make([]*common.UpstreamConfig, 0, len(project.Upstreams)+len(s.Providers))
	var unresolved []string
	for _, u := range project.Upstreams {
		switch upstreamNetworkID(u) {
		case s.Network:
			upstreams = append(upstreams, u)
		case "":
			unresolved = append(unresolved, u.Id)
		}
	}
	if len(unresolved) > 0 {
		// Their chain is detected at runtime (chainId 0, vendor shorthand
		// endpoints): dropping them would test a smaller set than the config runs.
		return fmt.Errorf("simulator: upstreams %v have no static network; set evm.chainId or svm.cluster, or list their provider under providers", unresolved)
	}
	logger := zerolog.Nop()
	for _, id := range s.Providers {
		i := slices.IndexFunc(project.Providers, func(p *common.ProviderConfig) bool { return p.Id == id })
		if i < 0 {
			return fmt.Errorf("simulator: provider %s not found in config", id)
		}
		pc := project.Providers[i]
		if allowed, decided := thirdparty.NetworkListsAllow(pc, s.Network); decided && !allowed {
			return fmt.Errorf("simulator: provider %s excludes network %s in its own onlyNetworks/ignoreNetworks", id, s.Network)
		}
		if pc.UpstreamIdTemplate == "" {
			pc.UpstreamIdTemplate = "<PROVIDER>-<NETWORK>"
		}
		u, err := thirdparty.NewProvider(&logger, pc, nil, project.UpstreamDefaults).BaseUpstreamConfig(s.Network)
		if err != nil {
			return fmt.Errorf("simulator: provider %s: %w", id, err)
		}
		upstreams = append(upstreams, u)
	}

	for _, u := range upstreams {
		u.CreditAllowance = nil
	}
	project.Networks = []*common.NetworkConfig{network}
	project.Upstreams = upstreams
	project.Providers = nil
	cfg.Projects = []*common.ProjectConfig{project}

	cfg.Database = nil
	cfg.Admin = nil
	cfg.Metrics = nil
	cfg.Tracing = nil
	cfg.HealthCheck = nil
	if cfg.RateLimiters != nil {
		cfg.RateLimiters.Store = nil
	}
	return nil
}

// architectureOf reads the network's architecture before SetDefaults runs:
// production YAML usually leaves it empty and relies on the evm block.
func architectureOf(n *common.NetworkConfig) common.NetworkArchitecture {
	if n.Architecture != "" {
		return n.Architecture
	}
	if n.Svm != nil {
		return common.ArchitectureSvm
	}
	return common.ArchitectureEvm
}

func upstreamNetworkID(u *common.UpstreamConfig) string {
	switch {
	case u.Evm != nil && u.Evm.ChainId != 0:
		return util.EvmNetworkId(u.Evm.ChainId)
	case u.Svm != nil && u.Svm.Cluster != "":
		return util.SvmNetworkId(u.Svm.Chain, u.Svm.Cluster)
	default:
		return ""
	}
}
