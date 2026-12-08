import assert from "node:assert/strict";
import { createServer } from "node:http";
import { after, before, beforeEach, describe, it } from "node:test";

import {
  ReleaseResolutionError,
  resolveReleaseRun,
  selectRun,
  validateVersion,
} from "./resolve-ci-run.mjs";

const REPOSITORY = "owner/repo";
const TAG = "v1.2.3";
const TAG_SHA = "a".repeat(40);
const OTHER_SHA = "b".repeat(40);
const WORKFLOW_ID = 42;

/** Minimal GitHub API double: keeps the resolver honest about its requests. */
function createApi() {
  const state = { visible: true, tagMissing: false, annotatedTag: false, tagSha: TAG_SHA, workflowId: WORKFLOW_ID };
  const runs = new Map();
  const requests = [];

  const server = createServer((req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    requests.push(url.pathname + url.search);
    const send = (status, body) => {
      res.writeHead(status, { "content-type": "application/json" });
      res.end(JSON.stringify(body));
    };

    if (req.headers.authorization !== "Bearer test-token") return send(401, { message: "bad token" });

    if (url.pathname === "/repos/owner/repo/actions/workflows/ci.yml") {
      return send(200, { id: state.workflowId, path: ".github/workflows/ci.yml" });
    }

    const tagMatch = url.pathname.match(/^\/repos\/owner\/repo\/git\/ref\/tags\/(.+)$/);
    if (tagMatch) {
      if (state.tagMissing) return send(404, { message: "Not Found" });
      return send(200, {
        object: state.annotatedTag
          ? { type: "tag", sha: "c".repeat(40) }
          : { type: "commit", sha: state.tagSha ?? TAG_SHA },
      });
    }

    const annotatedMatch = url.pathname.match(/^\/repos\/owner\/repo\/git\/tags\/(.+)$/);
    if (annotatedMatch) {
      return send(200, { object: { type: "commit", sha: state.tagSha ?? TAG_SHA } });
    }

    const runMatch = url.pathname.match(/^\/repos\/owner\/repo\/actions\/runs\/(\d+)$/);
    if (runMatch) {
      const run = runs.get(Number(runMatch[1]));
      return run ? send(200, run) : send(404, { message: "Not Found" });
    }

    const listMatch = url.pathname.match(/^\/repos\/owner\/repo\/actions\/workflows\/(\d+)\/runs$/);
    if (listMatch) {
      const matching = [...runs.values()].filter(
        (run) =>
          state.visible &&
          run.workflow_id === Number(listMatch[1]) &&
          run.head_sha === url.searchParams.get("head_sha") &&
          run.head_branch === url.searchParams.get("branch"),
      );
      return send(200, { workflow_runs: matching });
    }

    return send(404, { message: `unexpected ${url.pathname}` });
  });

  return {
    server,
    state,
    runs,
    requests,
    addRun(run) {
      runs.set(run.id, run);
      return run;
    },
  };
}

function runFixture(overrides = {}) {
  return {
    id: 1001,
    workflow_id: WORKFLOW_ID,
    path: ".github/workflows/ci.yml",
    event: "push",
    head_branch: TAG,
    head_sha: TAG_SHA,
    status: "completed",
    conclusion: "success",
    created_at: "2026-12-01T00:00:00Z",
    html_url: "https://example.test/run/1001",
    ...overrides,
  };
}

let api;
let apiRoot;

before(async () => {
  api = createApi();
  await new Promise((resolve) => api.server.listen(0, "127.0.0.1", resolve));
  apiRoot = `http://127.0.0.1:${api.server.address().port}`;
});

after(async () => {
  await new Promise((resolve) => api.server.close(resolve));
});

beforeEach(() => {
  api.runs.clear();
  api.requests.length = 0;
  api.state.visible = true;
  api.state.tagMissing = false;
  api.state.annotatedTag = false;
  api.state.tagSha = TAG_SHA;
  api.state.workflowId = WORKFLOW_ID;
});

const resolve = (options = {}) =>
  resolveReleaseRun({
    version: TAG,
    repository: REPOSITORY,
    token: "test-token",
    apiRoot,
    timeoutMinutes: 1,
    pollSeconds: 1,
    sleep: async () => {},
    ...options,
  });

const advancingClock = (step = 61_000) => {
  let tick = 0;
  return () => (tick += step);
};

describe("validateVersion", () => {
  it("accepts Docker-compatible release tags", () => {
    for (const version of ["v1.2.3", "v0.0.1-beta29", "1.0", "release_2026.01"]) {
      assert.equal(validateVersion(version), version);
    }
  });

  it("rejects empty, spaced, slash and overlong tags", () => {
    for (const version of ["", " v1", "v1 ", "v1/2", "v1 2", "a".repeat(129)]) {
      assert.throws(() => validateVersion(version), ReleaseResolutionError);
    }
  });
});

describe("selectRun", () => {
  const expected = { headSha: TAG_SHA, tag: TAG, workflowId: WORKFLOW_ID };

  it("keeps the tag run and ignores a same-commit main run", () => {
    const tagRun = runFixture({ id: 10 });
    const mainRun = runFixture({ id: 11, head_branch: "main" });
    assert.equal(selectRun([mainRun, tagRun], expected)?.id, 10);
  });

  it("picks the newest matching ci tag run", () => {
    const older = runFixture({ id: 1, created_at: "2026-12-01T00:00:00Z" });
    const newer = runFixture({ id: 2, created_at: "2026-12-02T00:00:00Z" });
    assert.equal(selectRun([older, newer], expected)?.id, 2);
  });

  it("rejects other workflows, events and commits", () => {
    const wrongWorkflow = runFixture({ id: 3, workflow_id: 999 });
    const pullRequest = runFixture({ id: 4, event: "pull_request" });
    const wrongCommit = runFixture({ id: 5, head_sha: OTHER_SHA });
    const manualDispatch = runFixture({ id: 6, event: "workflow_dispatch" });

    assert.equal(selectRun([wrongWorkflow, pullRequest, wrongCommit, manualDispatch], expected), undefined);
  });
});

describe("resolveReleaseRun", () => {
  it("resolves an annotated tag and waits for the matching ci run", async () => {
    api.state.annotatedTag = true;
    api.addRun(runFixture({ id: 2001, status: "in_progress", conclusion: null }));
    let polls = 0;
    const result = await resolve({
      sleep: async () => {
        polls += 1;
        api.runs.get(2001).status = "completed";
        api.runs.get(2001).conclusion = "success";
      },
    });

    assert.equal(result.runId, 2001);
    assert.equal(result.headSha, TAG_SHA);
    assert.equal(result.tag, TAG);
    assert.equal(polls, 1);
    assert.ok(
      api.requests.some((path) =>
        path.startsWith(
          "/repos/owner/repo/actions/workflows/42/runs?branch=v1.2.3&event=push&head_sha=",
        ),
      ),
    );
  });

  it("rejects a manual run id built from another commit", async () => {
    api.addRun(runFixture({ id: 3001, head_sha: OTHER_SHA }));
    await assert.rejects(resolve({ ciRunId: "3001" }), /is not a ci tag push/);
  });

  it("rejects a manual run id whose run belongs to another workflow", async () => {
    api.addRun(runFixture({ id: 3002, workflow_id: 999 }));
    await assert.rejects(resolve({ ciRunId: "3002" }), /is not a ci tag push/);
  });

  it("accepts an exact manual run id and never lists runs", async () => {
    api.addRun(runFixture({ id: 3003 }));
    const result = await resolve({ ciRunId: "3003" });

    assert.equal(result.runId, 3003);
    assert.ok(!api.requests.some((path) => path.includes("/actions/workflows/42/runs")));
  });

  it("fails when the ci run concluded unsuccessfully", async () => {
    api.addRun(runFixture({ id: 4001, conclusion: "failure" }));
    await assert.rejects(resolve({ ciRunId: "4001" }), /concluded 'failure'/);
  });

  it("times out when the tag has no ci run", async () => {
    await assert.rejects(resolve({ now: advancingClock() }), /timed out waiting for a ci run/);
  });

  it("fails when the tag does not exist", async () => {
    api.state.tagMissing = true;
    await assert.rejects(resolve(), /does not exist/);
  });

  it("times out when only a different commit has a ci run", async () => {
    api.state.tagSha = OTHER_SHA;
    api.addRun(runFixture({ id: 5001 }));
    await assert.rejects(resolve({ now: advancingClock() }), /commit b{40}/);
  });

  it("fails when waiting exceeds the timeout", async () => {
    api.addRun(runFixture({ id: 6001, status: "queued", conclusion: null }));
    await assert.rejects(
      resolve({ ciRunId: "6001", now: advancingClock() }),
      /timed out waiting for ci run 6001/,
    );
  });

  it("rejects non-numeric manual run ids before any request", async () => {
    await assert.rejects(resolve({ ciRunId: "12x" }), /must be numeric/);
    assert.equal(api.requests.length, 0);
  });
});
