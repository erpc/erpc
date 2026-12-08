import test from "node:test";
import assert from "node:assert/strict";
import { checkPublicHygiene } from "./check-public-hygiene.mjs";

const stubVisibility = (publicRepos = new Set()) => async (owner, repo) =>
  publicRepos.has(`${owner}/${repo}`.toLowerCase()) ? "public" : "private";

test("allows ordinary technical prose that mentions standards and hyphenated terms", async () => {
  const cases = [
    { title: "fix(http): Fixes UTF-8 decoding of headers", body: "- Fixes UTF-8 decoding of headers" },
    { title: "fix(hash): fixes sha-256 mismatch", body: "- fixes sha-256 mismatch in response digest" },
    { title: "fix: closes http-2 stream leak", body: "Closes http-2 stream leak on idle disconnect." },
    { title: "feat(evm): implements MIP-16 native query", body: "Implements MIP-16." },
    { title: "feat(evm): support EIP-4844 blob base fee", body: "Refs EIP-4844.\nFixes KZG-4844 verification edge case." },
    { title: "fix(svm): align error codes", body: "See anza-xyz/agave#7937 and #1234.\n<!-- Fixes PROJ-999 inside HTML comment -->" },
  ];

  for (const tc of cases) {
    const { errors } = await checkPublicHygiene({
      ...tc,
      checkRepoVisibility: stubVisibility(new Set(["anza-xyz/agave"])),
    });
    assert.deepEqual(errors, [], `expected 0 errors for ${JSON.stringify(tc)}, got ${JSON.stringify(errors)}`);
  }
});

test("catches private tracker IDs across colon, standalone, scope, and prefix forms", async () => {
  const cases = [
    { title: "fix(rpc): retry guard", body: "Fixes: INFRA-7828", expectId: "INFRA-7828" },
    { title: "fix(INFRA-7828): retry guard", body: "Guard retries.", expectId: "INFRA-7828" },
    { title: "INFRA-7828 retry guard", body: "Guard retries.", expectId: "INFRA-7828" },
    { title: "[PROJ-42] retry guard", body: "Guard retries.", expectId: "PROJ-42" },
    { title: "fix(query): map transient errors", body: "- Fixes PROJ-672\n- Keep retryable.", expectId: "PROJ-672" },
    { title: "feat(svm): add reader path", body: "Implements PROJ-804.", expectId: "PROJ-804" },
    { title: "fix(policy): lag check", body: "Part of PROJ-585.", expectId: "PROJ-585" },
    { title: "fix(cache): warm pool", body: "Context: Linear PROJ-711.", expectId: "PROJ-711" },
  ];

  for (const tc of cases) {
    const { errors } = await checkPublicHygiene({
      title: tc.title,
      body: tc.body,
      checkRepoVisibility: stubVisibility(),
    });
    assert.equal(errors.length, 1, `expected 1 error for ${tc.title} / ${tc.body}`);
    assert.match(errors[0], new RegExp(tc.expectId));
  }
});

test("catches private URLs and private cross-repo references", async () => {
  const { errors } = await checkPublicHygiene({
    title: "fix(evm): block receipts",
    body: [
      "- Related: private-org/internal-repo#1387",
      "- Thread: https://example.slack.com/archives/C12345/p1700000000",
      "- Ticket: https://linear.app/example/issue/PROJ-123",
      "- Public OSS ref: https://github.com/golang/go/issues/12345",
    ].join("\n"),
    checkRepoVisibility: stubVisibility(new Set(["golang/go"])),
  });

  assert.equal(errors.length, 3, `expected 3 errors, got ${JSON.stringify(errors)}`);
  assert.ok(errors.some((e) => e.includes("Slack archive URL")));
  assert.ok(errors.some((e) => e.includes("Linear issue URL")));
  assert.ok(errors.some((e) => e.includes("private-org/internal-repo#1387")));
});
