package common

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func loadYAMLConfig(t *testing.T, content string) (*Config, error) {
	t.Helper()
	fs := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(fs, "erpc.yaml", []byte(content), 0644))
	return LoadConfig(fs, "erpc.yaml", nil)
}

func TestSharedRefs_HappyPathAndInlineParity(t *testing.T) {
	sharedYAML := `
rateLimiters:
  budgets:
    - id: shared-budget
      rules:
        - method: "*"
          maxCount: 100
          period: 1s

shared:
  auth:
    standard:
      strategies:
        - name: static-key
          type: secret
          rateLimitBudget: shared-budget
          secret:
            id: backend
            value: super-secret-token
        - name: jwt-users
          type: jwt
          jwt:
            allowedIssuers:
              - https://issuer.example.com
            allowedAudiences:
              - rpc-api
            allowedAlgorithms:
              - RS256
            verificationJwksUrl: https://issuer.example.com/.well-known/jwks.json
  networkDefaults:
    evm-standard:
      rateLimitBudget: shared-budget
      multiplexing: false
      cacheKeySuffix: prod-v1
      maxClientBatchSize: 50
      failover:
        onDefaultsExhausted: true
      directiveDefaults:
        retryEmpty: true
        skipCacheRead: false
      evm:
        getLogsMaxAllowedRange: 5000
        integrity:
          enforceHighestBlock: true
          enforceGetLogsBlockRange: true
      failsafe:
        - matchMethod: "*"
          timeout:
            duration: 15s
          retry:
            maxAttempts: 3
            delay: 100ms
          hedge:
            delay: 500ms
            maxCount: 1

projects:
  - id: ethereum
    authRef: standard
    networkDefaultsRef: evm-standard
    networks:
      - architecture: evm
        evm:
          chainId: 1
    upstreams:
      - id: eth-1
        endpoint: https://eth-1.example.com
`

	inlineYAML := `
rateLimiters:
  budgets:
    - id: shared-budget
      rules:
        - method: "*"
          maxCount: 100
          period: 1s

projects:
  - id: ethereum
    auth:
      strategies:
        - name: static-key
          type: secret
          rateLimitBudget: shared-budget
          secret:
            id: backend
            value: super-secret-token
        - name: jwt-users
          type: jwt
          jwt:
            allowedIssuers:
              - https://issuer.example.com
            allowedAudiences:
              - rpc-api
            allowedAlgorithms:
              - RS256
            verificationJwksUrl: https://issuer.example.com/.well-known/jwks.json
    networkDefaults:
      rateLimitBudget: shared-budget
      multiplexing: false
      cacheKeySuffix: prod-v1
      maxClientBatchSize: 50
      failover:
        onDefaultsExhausted: true
      directiveDefaults:
        retryEmpty: true
        skipCacheRead: false
      evm:
        getLogsMaxAllowedRange: 5000
        integrity:
          enforceHighestBlock: true
          enforceGetLogsBlockRange: true
      failsafe:
        - matchMethod: "*"
          timeout:
            duration: 15s
          retry:
            maxAttempts: 3
            delay: 100ms
          hedge:
            delay: 500ms
            maxCount: 1
    networks:
      - architecture: evm
        evm:
          chainId: 1
    upstreams:
      - id: eth-1
        endpoint: https://eth-1.example.com
`

	refCfg, err := loadYAMLConfig(t, sharedYAML)
	require.NoError(t, err)

	inlineCfg, err := loadYAMLConfig(t, inlineYAML)
	require.NoError(t, err)

	require.Len(t, refCfg.Projects, 1)
	require.Len(t, inlineCfg.Projects, 1)

	// Ref fields are cleared after resolution, so the resolved ProjectConfig
	// matches the inline ProjectConfig field-for-field.
	assert.Empty(t, refCfg.Projects[0].AuthRef)
	assert.Empty(t, refCfg.Projects[0].NetworkDefaultsRef)
	assert.Equal(t, inlineCfg.Projects[0], refCfg.Projects[0])

	// Secret value must survive deep-cloning verbatim (not redacted).
	require.NotNil(t, refCfg.Projects[0].Auth)
	require.Len(t, refCfg.Projects[0].Auth.Strategies, 2)
	assert.Equal(t, "super-secret-token", refCfg.Projects[0].Auth.Strategies[0].Secret.Value)

	// Serialized JSON/YAML must still redact secrets in both shared and project copies.
	jsonBytes, err := json.Marshal(refCfg)
	require.NoError(t, err)
	assert.NotContains(t, string(jsonBytes), "super-secret-token")

	yamlBytes, err := yaml.Marshal(refCfg)
	require.NoError(t, err)
	assert.NotContains(t, string(yamlBytes), "super-secret-token")

	// Reloading the marshaled YAML (e.g. dump-config output) must succeed
	// without triggering mutual-exclusion errors.
	reloadedCfg, err := loadYAMLConfig(t, string(yamlBytes))
	require.NoError(t, err)
	require.Len(t, reloadedCfg.Projects, 1)
	assert.Equal(t, "ethereum", reloadedCfg.Projects[0].Id)
}

func TestSharedRefs_MultiProjectSharingAndIsolation(t *testing.T) {
	cfgYAML := `
shared:
  auth:
    common-auth:
      strategies:
        - type: secret
          secret:
            id: shared-caller
            value: shared-secret-123
  networkDefaults:
    evm-default:
      maxClientBatchSize: 25
      evm:
        getLogsMaxAllowedRange: 10000
      failsafe:
        - matchMethod: "*"
          timeout:
            duration: 10s
          retry:
            maxAttempts: 2
            delay: 50ms

projects:
  - id: proj-a
    authRef: common-auth
    networkDefaultsRef: evm-default
    networks:
      - architecture: evm
        evm:
          chainId: 1
          getLogsMaxAllowedRange: 2000
    upstreams:
      - id: a-1
        endpoint: https://a.example.com
  - id: proj-b
    authRef: common-auth
    networkDefaultsRef: evm-default
    networks:
      - architecture: evm
        evm:
          chainId: 137
    upstreams:
      - id: b-1
        endpoint: https://b.example.com
  - id: proj-mixed-inline-nd
    authRef: common-auth
    networkDefaults:
      maxClientBatchSize: 5
    networks:
      - architecture: evm
        evm:
          chainId: 42161
    upstreams:
      - id: c-1
        endpoint: https://c.example.com
  - id: proj-mixed-inline-auth
    auth:
      strategies:
        - type: secret
          secret:
            id: custom
            value: custom-secret
    networkDefaultsRef: evm-default
    networks:
      - architecture: evm
        evm:
          chainId: 10
    upstreams:
      - id: d-1
        endpoint: https://d.example.com
`

	cfg, err := loadYAMLConfig(t, cfgYAML)
	require.NoError(t, err)
	require.Len(t, cfg.Projects, 4)

	projA, projB, projC, projD := cfg.Projects[0], cfg.Projects[1], cfg.Projects[2], cfg.Projects[3]

	// Verify effective values and per-network override isolation.
	assert.Equal(t, int64(2000), projA.Networks[0].Evm.GetLogsMaxAllowedRange)
	assert.Equal(t, int64(10000), projB.Networks[0].Evm.GetLogsMaxAllowedRange)
	assert.Equal(t, 25, *projA.NetworkDefaults.MaxClientBatchSize)
	assert.Equal(t, 25, *projB.NetworkDefaults.MaxClientBatchSize)
	assert.Equal(t, 5, *projC.NetworkDefaults.MaxClientBatchSize)
	assert.Equal(t, 25, *projD.NetworkDefaults.MaxClientBatchSize)

	assert.Equal(t, "shared-secret-123", projA.Auth.Strategies[0].Secret.Value)
	assert.Equal(t, "shared-secret-123", projB.Auth.Strategies[0].Secret.Value)
	assert.Equal(t, "shared-secret-123", projC.Auth.Strategies[0].Secret.Value)
	assert.Equal(t, "custom-secret", projD.Auth.Strategies[0].Secret.Value)

	// Deep-clone isolation: mutating projA must not affect projB or cfg.Shared.
	projA.Auth.Strategies[0].Secret.Value = "mutated"
	*projA.NetworkDefaults.MaxClientBatchSize = 999
	projA.NetworkDefaults.Failsafe[0].Retry.MaxAttempts = 99

	assert.Equal(t, "shared-secret-123", projB.Auth.Strategies[0].Secret.Value)
	assert.Equal(t, "shared-secret-123", cfg.Shared.Auth["common-auth"].Strategies[0].Secret.Value)
	assert.Equal(t, 25, *projB.NetworkDefaults.MaxClientBatchSize)
	assert.Equal(t, 25, *cfg.Shared.NetworkDefaults["evm-default"].MaxClientBatchSize)
	assert.Equal(t, 2, projB.NetworkDefaults.Failsafe[0].Retry.MaxAttempts)
	assert.Equal(t, 2, cfg.Shared.NetworkDefaults["evm-default"].Failsafe[0].Retry.MaxAttempts)
}

func TestSharedRefs_PreservesUnexportedFlags(t *testing.T) {
	cfgYAML := `
shared:
  networkDefaults:
    consensus-and-hedge:
      failsafe:
        - matchMethod: "*"
          hedge:
            delay: 200ms
            maxCount: 1
            skipOnRetry: false
            stopOnFastFailure: false
          consensus:
            maxParticipants: 3
            agreementThreshold: 2
            fireAndForget: false
            lazyParticipants: false

projects:
  - id: p1
    networkDefaultsRef: consensus-and-hedge
    networks:
      - architecture: evm
        evm:
          chainId: 1
    upstreams:
      - id: u1
        endpoint: https://u1.example.com
`

	cfg, err := loadYAMLConfig(t, cfgYAML)
	require.NoError(t, err)

	fs := cfg.Projects[0].NetworkDefaults.Failsafe[0]
	require.NotNil(t, fs.Hedge)
	assert.True(t, fs.Hedge.skipOnRetrySet)
	assert.False(t, fs.Hedge.SkipOnRetry)
	assert.True(t, fs.Hedge.stopOnFastFailureSet)
	assert.False(t, fs.Hedge.StopOnFastFailure)

	require.NotNil(t, fs.Consensus)
	assert.True(t, fs.Consensus.fireAndForgetSet)
	assert.False(t, fs.Consensus.FireAndForget)
	assert.True(t, fs.Consensus.lazyParticipantsSet)
	assert.False(t, fs.Consensus.LazyParticipants)
}

func TestSharedRefs_Errors(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "unknown authRef without shared section",
			yaml: `
projects:
  - id: p1
    authRef: missing
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': authRef 'missing' not found in shared.auth (available: none defined)",
		},
		{
			name: "unknown authRef with shared section",
			yaml: `
shared:
  auth:
    zebra:
      strategies:
        - type: secret
          secret:
            value: abc
    alpha:
      strategies:
        - type: secret
          secret:
            value: def
projects:
  - id: p1
    authRef: missing
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': authRef 'missing' not found in shared.auth (available: alpha, zebra)",
		},
		{
			name: "unknown networkDefaultsRef without shared section",
			yaml: `
projects:
  - id: p1
    networkDefaultsRef: missing-nd
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': networkDefaultsRef 'missing-nd' not found in shared.networkDefaults (available: none defined)",
		},
		{
			name: "unknown networkDefaultsRef with shared section",
			yaml: `
shared:
  networkDefaults:
    svm-std:
      maxClientBatchSize: 10
    evm-std:
      maxClientBatchSize: 20
projects:
  - id: p1
    networkDefaultsRef: missing-nd
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': networkDefaultsRef 'missing-nd' not found in shared.networkDefaults (available: evm-std, svm-std)",
		},
		{
			name: "blank authRef",
			yaml: `
shared:
  auth:
    ok:
      strategies:
        - type: secret
          secret:
            value: abc
projects:
  - id: p1
    authRef: "   "
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': authRef must not be blank",
		},
		{
			name: "blank networkDefaultsRef",
			yaml: `
shared:
  networkDefaults:
    ok:
      maxClientBatchSize: 10
projects:
  - id: p1
    networkDefaultsRef: "   "
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': networkDefaultsRef must not be blank",
		},
		{
			name: "both auth and authRef set",
			yaml: `
shared:
  auth:
    standard:
      strategies:
        - type: secret
          secret:
            value: abc
projects:
  - id: p1
    authRef: standard
    auth:
      strategies:
        - type: secret
          secret:
            value: xyz
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': auth and authRef cannot both be set",
		},
		{
			name: "both networkDefaults and networkDefaultsRef set",
			yaml: `
shared:
  networkDefaults:
    standard:
      maxClientBatchSize: 10
projects:
  - id: p1
    networkDefaultsRef: standard
    networkDefaults:
      maxClientBatchSize: 20
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': networkDefaults and networkDefaultsRef cannot both be set",
		},
		{
			name: "referenced shared.auth entry is empty/nil",
			yaml: `
shared:
  auth:
    empty-entry:
projects:
  - id: p1
    authRef: empty-entry
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': shared.auth['empty-entry'] is empty",
		},
		{
			name: "referenced shared.networkDefaults entry is empty/nil",
			yaml: `
shared:
  networkDefaults:
    empty-entry:
projects:
  - id: p1
    networkDefaultsRef: empty-entry
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "project 'p1': shared.networkDefaults['empty-entry'] is empty",
		},
		{
			name: "unused invalid shared.auth fails validation",
			yaml: `
shared:
  auth:
    broken:
      strategies: []
projects:
  - id: p1
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "shared.auth['broken']",
		},
		{
			name: "unused nil shared.auth fails validation",
			yaml: `
shared:
  auth:
    empty-unused:
projects:
  - id: p1
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "shared.auth['empty-unused'] must not be empty",
		},
		{
			name: "unused invalid shared.networkDefaults fails validation",
			yaml: `
shared:
  networkDefaults:
    broken:
      maxClientBatchSize: -5
projects:
  - id: p1
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "shared.networkDefaults['broken']",
		},
		{
			name: "unused shared.networkDefaults with unknown rateLimitBudget fails validation",
			yaml: `
shared:
  networkDefaults:
    broken:
      rateLimitBudget: does-not-exist
projects:
  - id: p1
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "shared.networkDefaults['broken'].rateLimitBudget 'does-not-exist' does not exist in config.rateLimiters",
		},
		{
			name: "unused shared.networkDefaults with invalid failsafe fails validation",
			yaml: `
shared:
  networkDefaults:
    broken:
      failsafe:
        - matchMethod: "*"
          matchRequestKind: bogus
projects:
  - id: p1
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "shared.networkDefaults['broken'].failsafe[0]",
		},
		{
			name: "unused shared.networkDefaults with invalid selectionPolicy fails validation",
			yaml: `
shared:
  networkDefaults:
    broken:
      selectionPolicy:
        evalInterval: 100ms
        evalTimeout: 500ms
projects:
  - id: p1
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "shared.networkDefaults['broken'].selectionPolicy",
		},
		{
			name: "empty key name in shared.auth fails validation",
			yaml: `
shared:
  auth:
    "":
      strategies:
        - type: secret
          secret:
            value: abc
projects:
  - id: p1
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "shared.auth entry name must not be empty",
		},
		{
			name: "empty key name in shared.networkDefaults fails validation",
			yaml: `
shared:
  networkDefaults:
    "   ":
      maxClientBatchSize: 10
projects:
  - id: p1
    upstreams:
      - endpoint: https://u1.example.com
`,
			wantErr: "shared.networkDefaults entry name must not be empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadYAMLConfig(t, tc.yaml)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestSharedRefs_ProgrammaticSetDefaultsAndValidateGuard(t *testing.T) {
	t.Run("SetDefaults resolves refs and is idempotent", func(t *testing.T) {
		batchSize := 42
		cfg := &Config{
			Shared: &SharedConfig{
				Auth: map[string]*AuthConfig{
					"a1": {
						Strategies: []*AuthStrategyConfig{
							{
								Type:   AuthTypeSecret,
								Secret: &SecretStrategyConfig{Id: "svc", Value: "tok"},
							},
						},
					},
				},
				NetworkDefaults: map[string]*NetworkDefaults{
					"nd1": {
						MaxClientBatchSize: &batchSize,
					},
				},
			},
			Projects: []*ProjectConfig{
				{
					Id:                 "p1",
					AuthRef:            "a1",
					NetworkDefaultsRef: "nd1",
					Upstreams:          []*UpstreamConfig{{Endpoint: "https://u1.example.com"}},
				},
			},
		}

		require.NoError(t, cfg.SetDefaults(nil))
		require.NoError(t, cfg.Validate())
		// Calling ResolveSharedRefs again must remain a no-op.
		require.NoError(t, cfg.ResolveSharedRefs())

		require.NotNil(t, cfg.Projects[0].Auth)
		assert.Equal(t, "tok", cfg.Projects[0].Auth.Strategies[0].Secret.Value)
		require.NotNil(t, cfg.Projects[0].NetworkDefaults)
		assert.Equal(t, 42, *cfg.Projects[0].NetworkDefaults.MaxClientBatchSize)
	})

	t.Run("Validate rejects unresolved authRef", func(t *testing.T) {
		p := &ProjectConfig{
			Id:      "p1",
			AuthRef: "a1",
		}
		err := p.Validate(&Config{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unresolved authRef 'a1'")
	})

	t.Run("Validate rejects unresolved networkDefaultsRef", func(t *testing.T) {
		p := &ProjectConfig{
			Id:                 "p1",
			NetworkDefaultsRef: "nd1",
		}
		err := p.Validate(&Config{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unresolved networkDefaultsRef 'nd1'")
	})
}

func TestSharedRefs_EnvExpansionAndLegacySingleFailsafe(t *testing.T) {
	t.Setenv("TEST_SHARED_AUTH_SECRET", "env-expanded-secret")

	cfgYAML := `
shared:
  auth:
    env-auth:
      strategies:
        - type: secret
          secret:
            id: env-user
            value: ${TEST_SHARED_AUTH_SECRET}
  networkDefaults:
    legacy-fs:
      failsafe:
        timeout:
          duration: 12s

projects:
  - id: p1
    authRef: env-auth
    networkDefaultsRef: legacy-fs
    networks:
      - architecture: evm
        evm:
          chainId: 1
    upstreams:
      - id: u1
        endpoint: https://u1.example.com
`

	cfg, err := loadYAMLConfig(t, cfgYAML)
	require.NoError(t, err)
	assert.Equal(t, "env-expanded-secret", cfg.Projects[0].Auth.Strategies[0].Secret.Value)
	require.Len(t, cfg.Projects[0].NetworkDefaults.Failsafe, 1)
	assert.Equal(t, Duration(12_000_000_000), cfg.Projects[0].NetworkDefaults.Failsafe[0].Timeout.Duration.Base)
}

func TestSharedRefs_TypeScriptConfig(t *testing.T) {
	dir := t.TempDir()
	tsPath := filepath.Join(dir, "erpc.ts")
	tsContent := `
export default {
  shared: {
    auth: {
      sharedAuth: {
        strategies: [
          {
            type: "secret",
            secret: { id: "ts-user", value: "ts-secret" },
          },
        ],
      },
    },
    networkDefaults: {
      evmStandard: {
        maxClientBatchSize: 30,
        selectionPolicy: {
          evalInterval: "1s",
          evalFunc: (upstreams: any[]) => upstreams,
        },
      },
    },
  },
  projects: [
    {
      id: "eth-a",
      authRef: "sharedAuth",
      networkDefaultsRef: "evmStandard",
      networks: [{ architecture: "evm", evm: { chainId: 1 } }],
      upstreams: [{ id: "u1", endpoint: "https://u1.example.com" }],
    },
    {
      id: "eth-b",
      authRef: "sharedAuth",
      networkDefaultsRef: "evmStandard",
      networks: [{ architecture: "evm", evm: { chainId: 10 } }],
      upstreams: [{ id: "u2", endpoint: "https://u2.example.com" }],
    },
  ],
};
`
	require.NoError(t, os.WriteFile(tsPath, []byte(tsContent), 0644))

	cfg, err := LoadConfig(afero.NewOsFs(), tsPath, nil)
	require.NoError(t, err)
	require.Len(t, cfg.Projects, 2)

	for _, p := range cfg.Projects {
		require.NotNil(t, p.Auth)
		assert.Equal(t, "ts-secret", p.Auth.Strategies[0].Secret.Value)
		require.NotNil(t, p.NetworkDefaults)
		assert.Equal(t, 30, *p.NetworkDefaults.MaxClientBatchSize)
		require.NotNil(t, p.NetworkDefaults.SelectionPolicy)
		assert.True(t, IsTSFunctionSentinel(p.NetworkDefaults.SelectionPolicy.EvalFunc))
		assert.Equal(t, p.NetworkDefaults.SelectionPolicy.EvalFunc, p.Networks[0].SelectionPolicy.EvalFunc)
	}
}

func TestSharedRefs_NetworkDefaultsValidationParity(t *testing.T) {
	// Six-space-indented block fits directly under both
	// `shared.networkDefaults.<name>:` and `projects[].networkDefaults:`.
	ndBlock := `      rateLimitBudget: std-budget
      maxClientBatchSize: 50
      failsafe:
        - matchMethod: "*"
          timeout:
            duration: 15s
          retry:
            maxAttempts: 3
            delay: 200ms
          hedge:
            delay: 500ms
            maxCount: 1
      selectionPolicy:
        evalInterval: 2s
        evalTimeout: 500ms
        evalFunc: |
          (upstreams) => upstreams
`

	rateLimiters := `
rateLimiters:
  budgets:
    - id: std-budget
      rules:
        - method: "*"
          maxCount: 100
          period: 1s
`

	inlineYAML := rateLimiters + `
projects:
  - id: p1
    networkDefaults:
` + ndBlock + `    networks:
      - architecture: evm
        evm:
          chainId: 1
    upstreams:
      - id: u1
        endpoint: https://u1.example.com
`

	sharedYAML := rateLimiters + `
shared:
  networkDefaults:
    evm-std:
` + ndBlock + `
projects:
  - id: p1
    networkDefaultsRef: evm-std
    networks:
      - architecture: evm
        evm:
          chainId: 1
    upstreams:
      - id: u1
        endpoint: https://u1.example.com
`

	inlineCfg, err := loadYAMLConfig(t, inlineYAML)
	require.NoError(t, err)
	sharedCfg, err := loadYAMLConfig(t, sharedYAML)
	require.NoError(t, err)

	require.NotNil(t, inlineCfg.Projects[0].NetworkDefaults.SelectionPolicy.CompiledProgram)
	require.NotNil(t, sharedCfg.Projects[0].NetworkDefaults.SelectionPolicy.CompiledProgram)

	inlineJSON, err := json.Marshal(inlineCfg.Projects[0].NetworkDefaults)
	require.NoError(t, err)
	sharedJSON, err := json.Marshal(sharedCfg.Projects[0].NetworkDefaults)
	require.NoError(t, err)

	assert.JSONEq(t, string(inlineJSON), string(sharedJSON))
}
