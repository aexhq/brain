import assert from "node:assert/strict";
import { createRequire } from "node:module";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";

const nodeModules = process.env.BRAIN_TEST_OPENCODE_NODE_MODULES ?? fileURLToPath(new URL("../node_modules", import.meta.url));
const directory = path.join(nodeModules, "gitlab-ai-provider");
const require = createRequire(path.join(directory, "package.json"));

for (const format of ["esm", "cjs"]) {
  test(`GitLab ${format} validates token headers with the patched dependency tree`, async () => {
    const { GitLabDirectAccessClient } = format === "esm"
      ? await import(pathToFileURL(path.join(directory, "dist", "index.mjs")).href)
      : require("gitlab-ai-provider");
    let response = { headers: { "x-gitlab-instance-id": "fixture" }, token: "fixture-token" };
    const client = new GitLabDirectAccessClient({
      instanceUrl: "http://127.0.0.1",
      getHeaders: () => ({}),
      fetch: async url => {
        assert.equal(url, "http://127.0.0.1/api/v4/ai/third_party_agents/direct_access");
        return Response.json(response);
      },
    });
    assert.deepEqual(await client.getDirectAccessToken(), response);
    response = { headers: { "x-gitlab-instance-id": 123 }, token: "fixture-token" };
    await assert.rejects(client.getDirectAccessToken(true), /expected string/i);
    response = { headers: {}, token: "refreshed-fixture-token" };
    assert.deepEqual(await client.getDirectAccessToken(true), response);
  });
}
