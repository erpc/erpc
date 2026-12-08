const PRIVATE_URL_PATTERNS = [
  { label: "Slack archive URL", re: /https?:\/\/[a-z0-9-]+\.slack\.com\/archives\/[^\s)>]+/gi },
  { label: "Linear issue URL", re: /https?:\/\/linear\.app\/[a-z0-9-]+\/issue\/[^\s)>]+/gi },
  { label: "Jira issue URL", re: /https?:\/\/[a-z0-9-]+\.atlassian\.net\/browse\/[^\s)>]+/gi },
  { label: "Notion workspace URL", re: /https?:\/\/(?:www\.)?notion\.so\/[^\s)>]+/gi },
];

// Public blockchain/internet standards that can legitimately appear in standalone
// "Implements EIP-4844." or "feat(MIP-16): ..." form.
const PUBLIC_STANDARD_PREFIXES = new Set([
  "EIP",
  "ERC",
  "MIP",
  "SIP",
  "RIP",
  "BIP",
  "RFC",
  "CVE",
  "CWE",
]);

// Matches strictly uppercase tracker keys (e.g. PROJ-123) only in unambiguous
// tracker positions so prose like "Fixes UTF-8 decoding", "fixes sha-256 mismatch",
// or "closes http-2 stream leak" never triggers false positives:
// 1. Standalone keyword line/bullet: "Fixes ABC-123.", "- Fixes: ABC-123", "Part of ABC-123"
// 2. Explicit "Linear ABC-123" reference anywhere
// 3. Title prefix or conventional-commit scope: "ABC-123 ...", "[ABC-123] ...", "fix(ABC-123): ..."
const LINKING_KEYWORD_RE =
  /^[ \t]*(?:[-*]\s*)?(?:fixes|closes|implements|resolves|part of|refs|tracked in)\s*:?\s+\[?([A-Z]{2,6}-\d+)\b(?:\]\([^)]*\))?[\s.)]*$/i;

const EXPLICIT_LINEAR_RE = /\b[Ll]inear\s*:?\s+\[?([A-Z]{2,6}-\d+)\b/g;

const TITLE_SCOPE_OR_PREFIX_RE =
  /^(?:\[?([A-Z]{2,6}-\d+)\]?(?:[:\s]|$)|[a-z]+\(\s*([A-Z]{2,6}-\d+)\s*\)\s*!?:)/;

const SHORT_REF_RE =
  /(?:^|[\s([`])([a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)\/([a-zA-Z0-9_.-]+)#(\d+)\b/g;

const URL_REF_RE =
  /https?:\/\/github\.com\/([a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)\/([a-zA-Z0-9_.-]+)\/(?:pull|issues)\/(\d+)\b/gi;

function isPrivateTrackerId(id) {
  const prefix = id.split("-")[0];
  return !PUBLIC_STANDARD_PREFIXES.has(prefix);
}

function stripHtmlComments(text) {
  let out = "";
  let i = 0;
  while (i < text.length) {
    const start = text.indexOf("<!--", i);
    if (start === -1) {
      out += text.slice(i);
      break;
    }
    out += text.slice(i, start);
    const end = text.indexOf("-->", start + 4);
    if (end === -1) {
      break;
    }
    i = end + 3;
  }
  return out;
}

/**
 * Checks a pull request title and body for non-public references.
 *
 * @param {object} opts
 * @param {string} opts.title
 * @param {string} opts.body
 * @param {(owner: string, repo: string) => Promise<"public" | "private" | "unknown">} opts.checkRepoVisibility
 * @returns {Promise<{ errors: string[], warnings: string[] }>}
 */
export async function checkPublicHygiene({ title = "", body = "", checkRepoVisibility }) {
  const cleanTitle = title.trim();
  const cleanBody = stripHtmlComments(body.replace(/\r\n?/g, "\n"));
  const combined = `${cleanTitle}\n${cleanBody}`;

  const errors = [];
  const warnings = [];
  const seenTrackerIds = new Set();

  // 1. Private workspace, chat, and issue tracker URLs.
  for (const { label, re } of PRIVATE_URL_PATTERNS) {
    const matches = combined.match(re);
    if (matches) {
      for (const m of new Set(matches)) {
        errors.push(`Remove ${label} from PR title/description: \`${m}\``);
      }
    }
  }

  // 2. Private issue tracker IDs in unambiguous tracker positions (strictly uppercase ID).
  const titleMatch = cleanTitle.match(TITLE_SCOPE_OR_PREFIX_RE);
  if (titleMatch) {
    const id = titleMatch[1] || titleMatch[2];
    if (id && isPrivateTrackerId(id)) {
      seenTrackerIds.add(id);
    }
  }

  for (const line of combined.split("\n")) {
    const kwMatch = line.match(LINKING_KEYWORD_RE);
    if (kwMatch) {
      // LINKING_KEYWORD_RE has /i for the keyword, so verify the captured ID is uppercase.
      const id = kwMatch[1];
      if (id === id.toUpperCase() && isPrivateTrackerId(id)) {
        seenTrackerIds.add(id);
      }
    }
  }

  for (const linMatch of combined.matchAll(EXPLICIT_LINEAR_RE)) {
    const id = linMatch[1];
    if (isPrivateTrackerId(id)) {
      seenTrackerIds.add(id);
    }
  }

  for (const id of seenTrackerIds) {
    errors.push(`Remove private issue tracker ID from PR title/description: \`${id}\``);
  }

  // 3. Cross-repository GitHub PR/issue references pointing to private or inaccessible repos.
  const crossRepoRefs = new Map();
  for (const re of [SHORT_REF_RE, URL_REF_RE]) {
    for (const match of combined.matchAll(re)) {
      const owner = match[1];
      const repo = match[2];
      const num = match[3];
      if (owner.toLowerCase() === "erpc") continue;
      const key = `${owner}/${repo}`.toLowerCase();
      if (!crossRepoRefs.has(key)) {
        crossRepoRefs.set(key, { owner, repo, sample: `${owner}/${repo}#${num}` });
      }
    }
  }

  for (const { owner, repo, sample } of crossRepoRefs.values()) {
    const visibility = await checkRepoVisibility(owner, repo);
    if (visibility === "private") {
      errors.push(
        `Remove reference to private or inaccessible repository \`${sample}\` — public PRs must stay self-contained.`
      );
    } else if (visibility === "unknown") {
      warnings.push(`Could not verify visibility of ${owner}/${repo}.`);
    }
  }

  return { errors, warnings };
}
