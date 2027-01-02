package erpc

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

func TestSharedRefs_EndToEndMultiProject(t *testing.T) {
	util.ResetGock()
	defer util.ResetGock()
	util.SetupMocksForEvmStatePoller()

	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  "0x7b",
		})

	yamlCfg := `
shared:
  auth:
    shared-secret:
      strategies:
        - type: secret
          secret:
            id: shared-client
            value: top-secret-key
  networkDefaults:
    capped-evm:
      maxClientBatchSize: 2
      evm:
        getLogsMaxAllowedRange: 1000

projects:
  - id: proj-alpha
    authRef: shared-secret
    networkDefaultsRef: capped-evm
    networks:
      - architecture: evm
        evm:
          chainId: 123
    upstreams:
      - id: rpc1
        type: evm
        endpoint: http://rpc1.localhost
        evm:
          chainId: 123
  - id: proj-beta
    authRef: shared-secret
    networkDefaultsRef: capped-evm
    networks:
      - architecture: evm
        evm:
          chainId: 123
    upstreams:
      - id: rpc1
        type: evm
        endpoint: http://rpc1.localhost
        evm:
          chainId: 123
`

	fs := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(fs, "erpc.yaml", []byte(yamlCfg), 0644))
	cfg, err := common.LoadConfig(fs, "erpc.yaml", nil)
	require.NoError(t, err)

	_, baseURL := httpPathsStart(t, cfg)

	client := &http.Client{}
	singleBody := `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`
	oversizedBatch := `[{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]},{"jsonrpc":"2.0","id":2,"method":"eth_chainId","params":[]},{"jsonrpc":"2.0","id":3,"method":"eth_chainId","params":[]}]`

	for _, projectID := range []string{"proj-alpha", "proj-beta"} {
		url := baseURL + "/" + projectID + "/evm/123"

		// Missing secret -> 401
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewBufferString(singleBody))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "project %s should reject unauthenticated request", projectID)

		// Valid shared secret -> 200
		req, err = http.NewRequest(http.MethodPost, url, bytes.NewBufferString(singleBody))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-ERPC-Secret-Token", "top-secret-key")
		resp, err = client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode, "project %s should accept shared secret", projectID)

		// Batch exceeding shared networkDefaults.maxClientBatchSize (2) -> 400
		req, err = http.NewRequest(http.MethodPost, url, bytes.NewBufferString(oversizedBatch))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-ERPC-Secret-Token", "top-secret-key")
		resp, err = client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "project %s should enforce shared maxClientBatchSize", projectID)
	}
}
