import assert from "node:assert/strict";
import test from "node:test";
import { resolveConfig } from "vite";

test("only the development server requires the running workspace's URL", async (t) => {
  // Replace the environment just for this test so a configured developer
  // machine exercises the same missing-target case as CI.
  const previous = process.env.CODEFLY_CLI_SERVER;
  t.after(() => {
    if (previous === undefined) delete process.env.CODEFLY_CLI_SERVER;
    else process.env.CODEFLY_CLI_SERVER = previous;
  });
  delete process.env.CODEFLY_CLI_SERVER;
  const options = { logLevel: "silent", configFile: new URL("./vite.config.ts", import.meta.url).pathname };
  await assert.rejects(resolveConfig(options, "serve"), /Set CODEFLY_CLI_SERVER/);
  await resolveConfig(options, "build");
  await resolveConfig(options, "serve", "production", "production", true);
  process.env.CODEFLY_CLI_SERVER = "https://dashboard.example";
  const config = await resolveConfig(options, "serve");
  assert.equal(config.server.proxy["/codefly.cli.v1.CLI"].target, process.env.CODEFLY_CLI_SERVER);
});
