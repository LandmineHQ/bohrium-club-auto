import assert from "node:assert/strict";
import { createServer } from "node:http";
import { after, before, beforeEach, describe, it } from "node:test";

import {
  ReleaseResolutionError,
  isCiRunForCommit,
  resolveReleaseRun,
  selectSuccessfulRun,
  validateVersion,
} from "./resolve-ci-run.mjs";

const REPOSITORY = "owner/repo";
const TAG = "v1.2.3";
const TAG_SHA = "a".repeat(40);
const OTHER_SHA = "b".repeat(40);
const WORKFLOW_ID = 42;

/** Minimal GitHub API double: keeps the resolver honest about its requests. */
function createApi() {
  const state = { tagMissing: false, annotatedTag: false, tagSha: TAG_SHA, workflowId: WORKFLOW_ID };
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
        (run) => run.head_sha === url.searchParams.get("head_sha"),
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
    head_branch: "main",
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
    ...options,
  });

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

describe("isCiRunForCommit", () => {
  const expected = { headSha: TAG_SHA, workflowId: WORKFLOW_ID };

  it("requires ci on main at the exact commit", () => {
    assert.equal(isCiRunForCommit(runFixture(), expected), true);
  });

  it("rejects a tag run, another branch, workflow or commit", () => {
    for (const run of [
      runFixture({ head_branch: TAG }),
      runFixture({ head_branch: "release" }),
      runFixture({ workflow_id: 999 }),
      runFixture({ path: ".github/workflows/other.yml" }),
      runFixture({ event: "pull_request" }),
      runFixture({ event: "workflow_dispatch" }),
      runFixture({ head_sha: OTHER_SHA }),
    ]) {
      assert.equal(isCiRunForCommit(run, expected), false);
    }
  });
});

describe("selectSuccessfulRun", () => {
  const expected = { headSha: TAG_SHA, workflowId: WORKFLOW_ID };

  it("ignores a same-commit tag run and picks the main run", () => {
    const tagRun = runFixture({ id: 11, head_branch: TAG });
    const mainRun = runFixture({ id: 10, created_at: "2026-12-01T00:00:00Z" });
    assert.equal(selectSuccessfulRun([tagRun, mainRun], expected).id, 10);
  });

  it("picks the newest successful main run", () => {
    const older = runFixture({ id: 1, created_at: "2026-12-01T00:00:00Z" });
    const newer = runFixture({ id: 2, created_at: "2026-12-02T00:00:00Z" });
    assert.equal(selectSuccessfulRun([older, newer], expected).id, 2);
  });

  it("skips a newer failed rerun in favour of an earlier success", () => {
    const failed = runFixture({ id: 2, conclusion: "failure", created_at: "2026-12-02T00:00:00Z" });
    const success = runFixture({ id: 1, created_at: "2026-12-01T00:00:00Z" });
    assert.equal(selectSuccessfulRun([failed, success], expected).id, 1);
  });

  it("fails immediately when the commit has no ci run", () => {
    assert.throws(() => selectSuccessfulRun([], expected), /has no ci push run on 'main'/);
  });

  it("reports the unfinished run without waiting", () => {
    const running = runFixture({ id: 5, status: "in_progress", conclusion: null });
    assert.throws(() => selectSuccessfulRun([running], expected), /no successful ci run: newest is run 5/);
  });

  it("reports a failed run without waiting", () => {
    const failed = runFixture({ id: 6, conclusion: "failure" });
    assert.throws(() => selectSuccessfulRun([failed], expected), /no successful ci run: newest is run 6 .*completed\/failure/);
  });
});

describe("resolveReleaseRun", () => {
  it("resolves an annotated tag to its successful main run with one lookup", async () => {
    api.state.annotatedTag = true;
    api.addRun(runFixture({ id: 2001 }));
    const result = await resolve();

    assert.equal(result.runId, 2001);
    assert.equal(result.headSha, TAG_SHA);
    assert.equal(result.tag, TAG);

    const lists = api.requests.filter((path) => path.includes("/runs?"));
    assert.equal(lists.length, 1);
    assert.ok(lists[0].includes(`head_sha=${TAG_SHA}`));
    assert.ok(lists[0].includes("event=push"));
    assert.ok(!api.requests.some((path) => path.includes("/actions/runs/")));
  });

  it("rejects a tag whose commit has no ci run, without listing twice", async () => {
    await assert.rejects(resolve(), /has no ci push run on 'main'/);
    assert.equal(api.requests.filter((path) => path.includes("/runs?")).length, 1);
  });

  it("rejects a commit whose ci run is still running", async () => {
    api.addRun(runFixture({ id: 2501, status: "queued", conclusion: null }));
    await assert.rejects(resolve(), /still running|no successful ci run/);
  });

  it("rejects a manual run id built from another commit", async () => {
    api.addRun(runFixture({ id: 3001, head_sha: OTHER_SHA }));
    await assert.rejects(resolve({ ciRunId: "3001" }), /is not the ci main push/);
  });

  it("rejects a manual run id whose run belongs to another workflow", async () => {
    api.addRun(runFixture({ id: 3002, workflow_id: 999 }));
    await assert.rejects(resolve({ ciRunId: "3002" }), /is not the ci main push/);
  });

  it("rejects a manual run id that is a tag push instead of main", async () => {
    api.addRun(runFixture({ id: 3004, head_branch: TAG }));
    await assert.rejects(resolve({ ciRunId: "3004" }), /event 'push', head_branch 'v1.2.3'/);
  });

  it("accepts an exact manual run id and never lists runs", async () => {
    api.addRun(runFixture({ id: 3003 }));
    const result = await resolve({ ciRunId: "3003" });

    assert.equal(result.runId, 3003);
    assert.ok(!api.requests.some((path) => path.includes("/runs?")));
  });

  it("fails when the manual ci run concluded unsuccessfully", async () => {
    api.addRun(runFixture({ id: 4001, conclusion: "failure" }));
    await assert.rejects(resolve({ ciRunId: "4001" }), /concluded 'failure'/);
  });

  it("fails when the manual ci run is still running", async () => {
    api.addRun(runFixture({ id: 4002, status: "in_progress", conclusion: null }));
    await assert.rejects(resolve({ ciRunId: "4002" }), /still running/);
  });

  it("fails when the manual ci run does not exist", async () => {
    await assert.rejects(resolve({ ciRunId: "4999" }), /does not exist/);
  });

  it("fails when the tag does not exist", async () => {
    api.state.tagMissing = true;
    await assert.rejects(resolve(), /does not exist/);
  });

  it("rejects non-numeric manual run ids before any request", async () => {
    await assert.rejects(resolve({ ciRunId: "12x" }), /must be numeric/);
    assert.equal(api.requests.length, 0);
  });
});
