/**
 * Compile-time tests for `@erpc-cloud/config` top-level `shared` registry typings.
 *
 * Run via:
 *   pnpm --filter @erpc-cloud/config test
 */

import {
  createConfig,
  type AuthConfig,
  type NetworkDefaults,
  type SharedConfig,
} from "../index";

const _sharedAuth: AuthConfig = {
  strategies: [
    {
      type: "secret",
      secret: { id: "backend", value: "token" },
    },
  ],
};

const _sharedDefaults: NetworkDefaults = {
  maxClientBatchSize: 50,
  evm: { getLogsMaxAllowedRange: 10_000 },
  failsafe: [
    {
      matchMethod: "*",
      timeout: { duration: "15s" },
      retry: { maxAttempts: 3, delay: "100ms" },
    },
  ],
};

const _sharedBlock: SharedConfig = {
  auth: { default: _sharedAuth },
  networkDefaults: { "evm-standard": _sharedDefaults },
};

const _configWithSharedRefs = createConfig({
  shared: _sharedBlock,
  projects: [
    {
      id: "eth-mainnet",
      authRef: "default",
      networkDefaultsRef: "evm-standard",
      networks: [{ architecture: "evm", evm: { chainId: 1 } }],
      upstreams: [{ id: "rpc-1", endpoint: "https://rpc-1.example.com" }],
    },
  ],
});

createConfig({
  projects: [
    {
      id: "bad-auth-ref-type",
      // @ts-expect-error — authRef must be a string
      authRef: 123,
    },
  ],
});

createConfig({
  projects: [
    {
      id: "bad-nd-ref-type",
      // @ts-expect-error — networkDefaultsRef must be a string
      networkDefaultsRef: true,
    },
  ],
});

void _configWithSharedRefs;
