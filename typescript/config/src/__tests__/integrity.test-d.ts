import type { NetworkConfig, ProjectConfig } from "../index";

const projectIntegrity: ProjectConfig["integrity"] = {
  level: "intrinsic",
  headerMode: "profiles",
  profiles: { strict: { level: "authoritative" } },
};

const networkIntegrity: NetworkConfig["integrity"] = {
  level: "corroborated",
};

const nestedIntegrity: ProjectConfig["integrity"] = {
  // @ts-expect-error The config loader expects settings directly under integrity.
  integritysettings: { level: "intrinsic" },
};
