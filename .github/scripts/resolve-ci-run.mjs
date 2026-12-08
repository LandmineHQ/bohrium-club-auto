#!/usr/bin/env node
// Resolves the ci workflow run that produced the artifacts for a release tag.
//
// Binding rule: a release may only publish binaries and images whose CI run
// head_sha equals the tag's peeled commit and whose head_branch is that tag.
// A manual run id is never trusted on its own; every candidate is checked on
// every poll so a rerun cannot redirect publication to another commit.
import { appendFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const CI_WORKFLOW_FILE = "ci.yml";
const CI_WORKFLOW_PATH = ".github/workflows/ci.yml";
const VERSION_PATTERN = /^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$/;
const DEFAULT_TIMEOUT_MINUTES = 60;
const DEFAULT_POLL_SECONDS = 15;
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

function positiveInteger(name, raw, fallback) {
  if (raw === undefined || raw === null || `${raw}`.trim() === "") return fallback;
  const value = Number(raw);
  if (!Number.isInteger(value) || value <= 0) {
    throw new ReleaseResolutionError(`${name} must be a positive integer, got '${raw}'`);
  }
  return value;
}

function requireEnv(env, name) {
  const value = (env[name] ?? "").trim();
  if (!value) throw new ReleaseResolutionError(`${name} is required`);
  return value;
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

    async listCiRuns({ headSha, tag, workflowId }) {
      const query = new URLSearchParams({
        branch: tag,
        event: "push",
        head_sha: headSha,
        per_page: "100",
      });
      const data = await request(
        `/repos/${repository}/actions/workflows/${workflowId}/runs?${query}`,
      );
      return Array.isArray(data.workflow_runs) ? data.workflow_runs : [];
    },

    async listArtifacts(runId) {
      const data = await request(`/repos/${repository}/actions/runs/${runId}/artifacts?per_page=100`);
      return Array.isArray(data.artifacts) ? data.artifacts : [];
    },
  };
}

export function isCiRunForCommit(run, { headSha, tag, workflowId }) {
  return (
    run?.workflow_id === workflowId &&
    run.event === "push" &&
    run.head_sha === headSha &&
    run.head_branch === tag
  );
}

export function selectRun(runs, expected) {
  return runs
    .filter((run) => isCiRunForCommit(run, expected))
    .sort((a, b) => {
      const byCreated = Date.parse(b.created_at ?? 0) - Date.parse(a.created_at ?? 0);
      return byCreated !== 0 ? byCreated : (b.id ?? 0) - (a.id ?? 0);
    })[0];
}

function isCompletedSuccess(run) {
  if (run.status !== "completed") return false;
  if (run.conclusion !== "success") {
    throw new ReleaseResolutionError(
      `ci run ${run.id} concluded '${run.conclusion}' instead of success`,
    );
  }
  return true;
}

async function waitForRun(client, candidate, expected, { deadline, pollMs, sleep, now }) {
  let run = candidate;
  for (;;) {
    if (!isCiRunForCommit(run, expected)) {
      throw new ReleaseResolutionError(
        `ci run ${candidate.id} changed identity while waiting` +
          ` (workflow '${run.workflow_id}', event '${run.event}',` +
          ` head_branch '${run.head_branch}', head_sha '${run.head_sha}')`,
      );
    }
    if (isCompletedSuccess(run)) return run;
    if (now() >= deadline) {
      throw new ReleaseResolutionError(
        `timed out waiting for ci run ${run.id}` +
          ` (status '${run.status}', conclusion '${run.conclusion ?? "none"}')`,
      );
    }
    await sleep(pollMs);
    run = await client.getRun(run.id);
  }
}

async function discoverRun(client, expected, { deadline, pollMs, sleep, now }) {
  for (;;) {
    const runs = await client.listCiRuns({
      headSha: expected.headSha,
      tag: expected.tag,
      workflowId: expected.workflowId,
    });
    const candidate = selectRun(runs, expected);
    if (candidate) return candidate;
    if (now() >= deadline) {
      throw new ReleaseResolutionError(
        `timed out waiting for a ci run for tag '${expected.tag}' commit ${expected.headSha}`,
      );
    }
    await sleep(pollMs);
  }
}

export async function resolveReleaseRun({
  version,
  ciRunId,
  repository,
  token,
  timeoutMinutes,
  pollSeconds,
  apiRoot,
  fetchImpl,
  sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
  now = Date.now,
}) {
  const tag = validateVersion(version);
  const timeout = positiveInteger("CI_WAIT_TIMEOUT_MINUTES", timeoutMinutes, DEFAULT_TIMEOUT_MINUTES);
  const poll = positiveInteger("CI_POLL_INTERVAL_SECONDS", pollSeconds, DEFAULT_POLL_SECONDS);
  const manualId = `${ciRunId ?? ""}`;
  if (manualId && !/^\d+$/.test(manualId)) {
    throw new ReleaseResolutionError(`ci_run_id must be numeric, got '${manualId}'`);
  }

  const deadline = now() + timeout * 60_000;
  const client = createGitHubClient({ token, repository, apiRoot, fetchImpl });
  const [headSha, workflow] = await Promise.all([
    client.resolveTagCommit(tag),
    client.getCiWorkflow(),
  ]);
  const expected = { headSha, tag, workflowId: workflow.id };

  let candidate;
  if (manualId) {
    candidate = await client.getRun(manualId);
    if (!isCiRunForCommit(candidate, expected)) {
      throw new ReleaseResolutionError(
        `ci run ${manualId} is not a ci tag push for '${tag}' at ${headSha}` +
          ` (workflow '${candidate.workflow_id}', event '${candidate.event}',` +
          ` head_branch '${candidate.head_branch}', head_sha '${candidate.head_sha}')`,
      );
    }
  } else {
    candidate = await discoverRun(client, expected, { deadline, pollMs: poll * 1000, sleep, now });
  }

  const run = await waitForRun(client, candidate, expected, {
    deadline,
    pollMs: poll * 1000,
    sleep,
    now,
  });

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
    repository: requireEnv(env, "REPOSITORY"),
    token: requireEnv(env, "GITHUB_TOKEN"),
    timeoutMinutes: env.CI_WAIT_TIMEOUT_MINUTES,
    pollSeconds: env.CI_POLL_INTERVAL_SECONDS,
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
