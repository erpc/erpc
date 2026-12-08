package common

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/erpc/erpc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvmVirtualFiltersConfig_DefaultsAndInheritance(t *testing.T) {
	cfg := &Config{
		Projects: []*ProjectConfig{{
			Id: "main",
			NetworkDefaults: &NetworkDefaults{
				Evm: &EvmNetworkConfig{
					VirtualFilters: &EvmVirtualFiltersConfig{
						Enabled:      true,
						MaxBlockSpan: 500,
					},
				},
			},
			Networks: []*NetworkConfig{
				{
					Architecture: ArchitectureEvm,
					Evm: &EvmNetworkConfig{
						ChainId:      137,
						ChainTracker: &EvmChainTrackerConfig{ReorgWindow: 256},
					},
				},
				{
					Architecture: ArchitectureEvm,
					Evm: &EvmNetworkConfig{
						ChainId: 1,
						VirtualFilters: &EvmVirtualFiltersConfig{
							Enabled:         true,
							Ttl:             Duration(2 * time.Minute),
							FollowCacheHead: util.BoolPtr(false),
						},
					},
				},
			},
			Upstreams: []*UpstreamConfig{{
				Id:       "up1",
				Endpoint: "http://rpc1.localhost",
				Evm:      &EvmUpstreamConfig{ChainId: 137},
			}, {
				Id:       "up2",
				Endpoint: "http://rpc2.localhost",
				Evm:      &EvmUpstreamConfig{ChainId: 1},
			}},
		}},
	}

	require.NoError(t, cfg.SetDefaults(&DefaultOptions{}))
	require.NoError(t, cfg.Validate())

	// Network 137 inherited virtualFilters from networkDefaults; ReorgWindow stays 0
	// so runtime resolves it from network 137's chainTracker.reorgWindow (256).
	vf137 := cfg.Projects[0].Networks[0].Evm.VirtualFilters
	require.NotNil(t, vf137)
	assert.True(t, vf137.Enabled)
	assert.Equal(t, Duration(DefaultVirtualFilterTtl), vf137.Ttl)
	assert.Equal(t, int64(500), vf137.MaxBlockSpan)
	assert.Equal(t, 0, vf137.ReorgWindow)
	assert.Equal(t, 256, cfg.Projects[0].Networks[0].Evm.ChainTracker.ReorgWindow)
	require.NotNil(t, vf137.FollowCacheHead)
	assert.True(t, *vf137.FollowCacheHead)

	// Network 1 kept its explicit overrides.
	vf1 := cfg.Projects[0].Networks[1].Evm.VirtualFilters
	require.NotNil(t, vf1)
	assert.True(t, vf1.Enabled)
	assert.Equal(t, Duration(2*time.Minute), vf1.Ttl)
	assert.Equal(t, DefaultVirtualFilterMaxBlockSpan, vf1.MaxBlockSpan)
	assert.Equal(t, 0, vf1.ReorgWindow)
	require.NotNil(t, vf1.FollowCacheHead)
	assert.False(t, *vf1.FollowCacheHead)
}

func TestEvmVirtualFiltersConfig_Validation(t *testing.T) {
	cases := []struct {
		name string
		vf   *EvmVirtualFiltersConfig
		want string
	}{
		{"ttl under 1s", &EvmVirtualFiltersConfig{Enabled: true, Ttl: Duration(500 * time.Millisecond)}, "virtualFilters.ttl"},
		{"negative ttl", &EvmVirtualFiltersConfig{Enabled: true, Ttl: Duration(-time.Second)}, "virtualFilters.ttl"},
		{"negative maxBlockSpan", &EvmVirtualFiltersConfig{Enabled: true, MaxBlockSpan: -1}, "virtualFilters.maxBlockSpan"},
		{"negative reorgWindow", &EvmVirtualFiltersConfig{Enabled: true, ReorgWindow: -1}, "virtualFilters.reorgWindow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := &EvmNetworkConfig{
				ChainId:                1,
				FallbackFinalityDepth:  1024,
				GetLogsMaxAllowedRange: 1000,
				VirtualFilters:         tc.vf,
			}
			err := e.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)

			// Defaults-only project (no explicit networks) must also reject
			// invalid virtualFilters before lazy/provider network creation.
			cfg := &Config{
				Projects: []*ProjectConfig{{
					Id: "defaults-only",
					NetworkDefaults: &NetworkDefaults{
						Evm: &EvmNetworkConfig{
							VirtualFilters: tc.vf,
						},
					},
					Upstreams: []*UpstreamConfig{{
						Id:       "up1",
						Endpoint: "http://rpc1.localhost",
						Evm:      &EvmUpstreamConfig{ChainId: 1},
					}},
				}},
			}
			require.NoError(t, cfg.SetDefaults(&DefaultOptions{}))
			err = cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "networkDefaults.evm."+tc.want)
		})
	}
}

func TestErrFilterNotFound_WireMapping(t *testing.T) {
	err := NewErrFilterNotFound("0xabc")
	assert.True(t, HasErrorCode(err, ErrCodeFilterNotFound))
	assert.True(t, IsClientError(err))
	assert.Equal(t, SeverityInfo, ClassifySeverity(err))

	var sc interface{ ErrorStatusCode() int }
	require.ErrorAs(t, err, &sc)
	assert.Equal(t, http.StatusOK, sc.ErrorStatusCode())

	var jre *ErrJsonRpcExceptionInternal
	require.True(t, errors.As(TranslateToJsonRpcException(err), &jre))
	assert.Equal(t, JsonRpcErrorCallException, jre.NormalizedCode())
	assert.Equal(t, "filter not found", jre.Message)
}

func TestEvmVirtualFiltersConfig_SharedStateBackendValidation(t *testing.T) {
	makeCfg := func(connector *ConnectorConfig) *Config {
		return &Config{
			Database: &DatabaseConfig{
				SharedState: &SharedStateConfig{
					ClusterKey: "vf-test",
					Connector:  connector,
				},
			},
			Projects: []*ProjectConfig{{
				Id: "main",
				Networks: []*NetworkConfig{{
					Architecture: ArchitectureEvm,
					Evm: &EvmNetworkConfig{
						ChainId:        1,
						VirtualFilters: &EvmVirtualFiltersConfig{Enabled: true},
					},
				}},
				Upstreams: []*UpstreamConfig{{
					Id:       "up1",
					Endpoint: "http://rpc1.localhost",
					Evm:      &EvmUpstreamConfig{ChainId: 1},
				}},
			}},
		}
	}

	// Supported backends: memory and redis pass validation.
	memCfg := makeCfg(&ConnectorConfig{
		Id:     "mem",
		Driver: DriverMemory,
		Memory: &MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
	})
	require.NoError(t, memCfg.SetDefaults(&DefaultOptions{}))
	require.NoError(t, memCfg.Validate())

	redisCfg := makeCfg(&ConnectorConfig{
		Id:     "redis",
		Driver: DriverRedis,
		Redis:  &RedisConnectorConfig{URI: "redis://127.0.0.1:6379"},
	})
	require.NoError(t, redisCfg.SetDefaults(&DefaultOptions{}))
	require.NoError(t, redisCfg.Validate())

	// Unsupported backends: postgresql and dynamodb must be rejected at startup.
	pgCfg := makeCfg(&ConnectorConfig{
		Id:     "pg",
		Driver: DriverPostgreSQL,
		PostgreSQL: &PostgreSQLConnectorConfig{
			ConnectionUri: "postgres://user:pass@localhost:5432/db",
			Table:         "shared_state",
		},
	})
	require.NoError(t, pgCfg.SetDefaults(&DefaultOptions{}))
	err := pgCfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "memory")
	assert.Contains(t, err.Error(), "redis")

	dynamoCfg := makeCfg(&ConnectorConfig{
		Id:     "ddb",
		Driver: DriverDynamoDB,
		DynamoDB: &DynamoDBConnectorConfig{
			Table:            "shared_state",
			Region:           "us-east-1",
			PartitionKeyName: "pk",
			RangeKeyName:     "rk",
		},
	})
	require.NoError(t, dynamoCfg.SetDefaults(&DefaultOptions{}))
	err = dynamoCfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "memory")
	assert.Contains(t, err.Error(), "redis")
}
