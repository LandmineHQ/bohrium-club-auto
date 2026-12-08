#!/usr/bin/env node
// Resolves the ci workflow run that produced the artifacts for a release tag.
//
// Binding rule: a release may only publish binaries and images whose ci run
// head_sha equals the tagged main commit and whose head_branch is `main`.
// `ci.yml` never runs on tags, so a tag push only starts this publish; the
// run itself is looked up exactly once. A run that is still in progress,
// unsuccessful, or belongs to another commit/workflow fails immediately
// instead of being polled or replaced by another run.
import { appendFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const CI_WORKFLOW_FILE = "ci.yml";
const CI_WORKFLOW_PATH = ".github/workflows/ci.yml";
const CI_BRANCH = "main";
const VERSION_PATTERN = /^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$/;
const SHA_PATTERN = /^[0-9a-f]{40}$/;
const API_ROOT = "https://api.github.com";

export class ReleaseResolutionError extends Error {}

export function validateVersion(version) {
  const value = `${version ?? ""}`;
  if (!VERSION_PATTERN.test(value)) {
    throw new ReleaseResolutionError(
      `invalid version '${value}' (Docker tag rules: start alphanumeric/_, then letters/digits/._-, max 128)`,
    );
  }
  return value;
}

function requireEnv(env, name) {
  const value = (env[name] ?? "").trim();
  if (!value) throw new ReleaseResolutionError(`${name} is required`);
  return value;
}

function requireSha(name, value) {
  const sha = `${value ?? ""}`.trim().toLowerCase();
  if (!SHA_PATTERN.test(sha)) {
    throw new ReleaseResolutionError(`${name} must be a full 40-character commit SHA, got '${value}'`);
  }
  return sha;
}

export function createGitHubClient({ token, repository, apiRoot = API_ROOT, fetchImpl = fetch }) {
  if (!token) throw new ReleaseResolutionError("GITHUB_TOKEN is required");
  if (!repository) throw new ReleaseResolutionError("REPOSITORY is required");

  let ciWorkflowPromise;

  async function request(path, { allowNotFound = false } = {}) {
    const response = await fetchImpl(`${apiRoot}${path}`, {
      headers: {
        Accept: "application/vnd.github+json",
        Authorization: `Bearer ${token}`,
        "X-GitHub-Api-Version": "2022-11-28",
      },
    });

    if (allowNotFound && response.status === 404) return null;
    if (!response.ok) {
      const body = await response.text().catch(() => "");
      throw new ReleaseResolutionError(
        `GitHub API ${path} returned HTTP ${response.status}: ${body.slice(0, 300)}`,
      );
    }
    return response.json();
  }

  return {
    async resolveTagCommit(tag) {
      const ref = await request(`/repos/${repository}/git/ref/tags/${encodeURIComponent(tag)}`, {
        allowNotFound: true,
      });
      if (!ref) throw new ReleaseResolutionError(`tag '${tag}' does not exist in ${repository}`);
      if (ref.object?.type === "commit") return ref.object.sha;
      if (ref.object?.type !== "tag") {
        throw new ReleaseResolutionError(`tag '${tag}' points at unsupported object ${ref.object?.type}`);
      }
      const annotated = await request(`/repos/${repository}/git/tags/${ref.object.sha}`);
      if (annotated.object?.type !== "commit") {
        throw new ReleaseResolutionError(`tag '${tag}' does not peel to a commit`);
      }
      return annotated.object.sha;
    },

    async getCiWorkflow() {
      ciWorkflowPromise ??= (async () => {
        const workflow = await request(
          `/repos/${repository}/actions/workflows/${CI_WORKFLOW_FILE}`,
          { allowNotFound: true },
        );
        if (!workflow) {
          throw new ReleaseResolutionError(
            `workflow '${CI_WORKFLOW_PATH}' does not exist in ${repository}`,
          );
        }
        if (workflow.path !== CI_WORKFLOW_PATH || !Number.isInteger(workflow.id)) {
          throw new ReleaseResolutionError(
            `workflow '${CI_WORKFLOW_FILE}' resolved to unexpected path '${workflow.path}'`,
          );
        }
        return workflow;
      })();
      return ciWorkflowPromise;
    },

    async getRun(runId) {
      const run = await request(`/repos/${repository}/actions/runs/${runId}`, { allowNotFound: true });
      if (!run) throw new ReleaseResolutionError(`ci run ${runId} does not exist in ${repository}`);
      return run;
    },

    async listCiRunsForCommit({ headSha, workflowId }) {
      const query = new URLSearchParams({
        head_sha: headSha,
        event: "push",
        per_page: "100",
      });
      const data = await request(
        `/repos/${repository}/actions/workflows/${workflowId}/runs?${query}`,
      );
      return Array.isArray(data.workflow_runs) ? data.workflow_runs : [];
    },
  };
}

/** A run belongs to the release only when it is ci's main push for that exact commit. */
export function isCiRunForCommit(run, { headSha, workflowId }) {
  return (
    run?.workflow_id === workflowId &&
    run.path === CI_WORKFLOW_PATH &&
    run.event === "push" &&
    run.head_branch === CI_BRANCH &&
    run.head_sha === headSha
  );
}

export function describeRun(run) {
  return (
    `run ${run?.id} (workflow '${run?.workflow_id}', path '${run?.path}',` +
    ` event '${run?.event}', head_branch '${run?.head_branch}',` +
    ` head_sha '${run?.head_sha}', ${run?.status}/${run?.conclusion ?? "none"})`
  );
}

/** Rejects any run that did not finish successfully; there is nothing to poll. */
export function assertRunSucceeded(run) {
  if (run.status !== "completed") {
    throw new ReleaseResolutionError(
      `${describeRun(run)} is still running; publish only an already-successful ci run`,
    );
  }
  if (run.conclusion !== "success") {
    throw new ReleaseResolutionError(
      `${describeRun(run)} concluded '${run.conclusion}' instead of success`,
    );
  }
}

/**
 * Picks the newest successful ci main run of the commit from a single listing.
 * Never waits: an unfinished or failed run is reported as the reason to stop.
 */
export function selectSuccessfulRun(runs, expected) {
  const candidates = runs.filter((run) => isCiRunForCommit(run, expected));
  if (candidates.length === 0) {
    throw new ReleaseResolutionError(
      `commit ${expected.headSha} has no ci push run on '${CI_BRANCH}';` +
        ` run ci on main before releasing (no run was searched for or awaited)`,
    );
  }
  const successes = candidates
    .filter((run) => run.status === "completed" && run.conclusion === "success")
    .sort((a, b) => {
      const byCreated = Date.parse(b.created_at ?? 0) - Date.parse(a.created_at ?? 0);
      return byCreated !== 0 ? byCreated : (b.id ?? 0) - (a.id ?? 0);
    });
  if (successes.length === 0) {
    const newest = candidates.sort((a, b) => (b.id ?? 0) - (a.id ?? 0))[0];
    throw new ReleaseResolutionError(
      `commit ${expected.headSha} has no successful ci run: newest is ${describeRun(newest)};` +
        ` finish or fix ci first, then release this commit`,
    );
  }
  return successes[0];
}

export async function resolveReleaseRun({
  version,
  ciRunId,
  pushedSha,
  repository,
  token,
  apiRoot,
  fetchImpl,
}) {
  const tag = validateVersion(version);
  const manualId = `${ciRunId ?? ""}`.trim();
  if (manualId && !/^\d+$/.test(manualId)) {
    throw new ReleaseResolutionError(`ci_run_id must be numeric, got '${manualId}'`);
  }

  const client = createGitHubClient({ token, repository, apiRoot, fetchImpl });
  const [headSha, workflow] = await Promise.all([
    client.resolveTagCommit(tag),
    client.getCiWorkflow(),
  ]);
  const expected = { headSha: requireSha(`commit of tag '${tag}'`, headSha), workflowId: workflow.id };

  const pushed = `${pushedSha ?? ""}`.trim();
  if (pushed && requireSha("GITHUB_SHA of the tag push", pushed) !== expected.headSha) {
    throw new ReleaseResolutionError(
      `tag '${tag}' peels to ${expected.headSha} but the pushed commit is ${pushed}`,
    );
  }

  const run = manualId
    ? await client.getRun(Number(manualId))
    : selectSuccessfulRun(await client.listCiRunsForCommit(expected), expected);

  if (!isCiRunForCommit(run, expected)) {
    throw new ReleaseResolutionError(
      `${describeRun(run)} is not the ci main push for tag '${tag}' at ${expected.headSha}`,
    );
  }
  assertRunSucceeded(run);

  return {
    runId: run.id,
    headSha: run.head_sha,
    runUrl: run.html_url,
    tag,
  };
}

export function writeOutputs(result, { outputPath, summaryPath, env = process.env } = {}) {
  const output = outputPath ?? env.GITHUB_OUTPUT;
  const summary = summaryPath ?? env.GITHUB_STEP_SUMMARY;
  if (output) {
    appendFileSync(output, `run_id=${result.runId}\nhead_sha=${result.headSha}\nrun_url=${result.runUrl}\n`);
  }
  if (summary) {
    appendFileSync(
      summary,
      [
        "### CI run resolved",
        "",
        `- tag: \`${result.tag}\``,
        `- commit: \`${result.headSha}\``,
        `- ci run: [${result.runId}](${result.runUrl})`,
        "",
      ].join("\n"),
    );
  }
}

async function main() {
  const env = process.env;
  const run = await resolveReleaseRun({
    version: requireEnv(env, "VERSION"),
    ciRunId: env.CI_RUN_ID,
    pushedSha: env.PUSHED_SHA,
    repository: requireEnv(env, "REPOSITORY"),
    token: requireEnv(env, "GITHUB_TOKEN"),
  });
  writeOutputs(run, { env });
  console.log(`resolved ci run ${run.runId} for ${run.tag} at ${run.headSha}`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch((error) => {
    const message = error instanceof Error ? error.message : String(error);
    console.error(`::error::${message}`);
    process.exit(1);
  });
}
