import assert from "node:assert/strict";
import { test } from "node:test";
import { Pi, Codex, OpenCode, PiWebAccess, Brain, BrainError, Model, ApiKey, CredentialReference, ManagedTool, AwsS3, Modal, E2B, Daytona } from "../dist/index.js";

test('embedded servers can assign their URL after construction and change it on restart', async () => {
  const requests = [];
  const brain = new Brain('', 'token', async request => {
    requests.push(request.url);
    return Response.json({ id: 'one' });
  });
  brain.url = 'http://127.0.0.1:8001';
  await brain.get('one');
  brain.url = 'http://127.0.0.1:8002';
  await brain.get('one');
  await brain.downloadAttachment('one', 'attachment');
  assert.deepEqual(requests, [
    'http://127.0.0.1:8001/sessions/one',
    'http://127.0.0.1:8002/sessions/one',
    'http://127.0.0.1:8002/sessions/one/attachments?reference=attachment',
  ]);
});

test('typed requests encode opaque IDs and preserve authentication, cancellation and redirect policy', async () => {
  const abort = new AbortController();
  let sent;
  const brain = new Brain('http://brain.test/ignored-base', 'private-token', async request => {
    sent = request;
    assert.equal(request.url, 'http://brain.test/sessions/customer%2Fa%20b');
    assert.equal(request.headers.get('authorization'), 'Bearer private-token');
    assert.equal(request.redirect, 'error');
    return Response.json({ id: 'customer/a b' });
  });
  await brain.get('customer/a b', abort.signal);
  abort.abort();
  assert.equal(sent.signal.aborted, true);
});

test('typed harness references select installed profiles without transmitting server settings', async () => {
  const bodies = [];
  const brain = new Brain('http://brain.test', 'token', async request => { bodies.push(await request.json()); return Response.json({ id: 'session' }); });
  for (const harness of [Pi({ name: 'research' }), Codex(), OpenCode()]) await brain.create({ harness, model: Model('openai/model') });
  assert.deepEqual(bodies.map(body => body.harness), ['research', 'codex', 'opencode']);
  await assert.rejects(brain.create({ harness: Pi({ plugins: [PiWebAccess({ config: { braveApiKey: 'private' } })] }), model: Model('openai/model') }), /Install harness options/);
  assert.equal(bodies.length, 3);
  assert.throws(() => Codex({ unknown: true }), /Unknown codex option/);
});

test('integration helpers keep credentials in private admission input and omit absent overrides', async () => {
  let wire;
  const brain = new Brain('http://brain.test', 'token', async request => {
    wire = await request.json();
    return Response.json({ id: 'session' });
  });
  await brain.create({ harness: Pi(), model: Model('openai/model'), tools: [
    AwsS3({ bucket: 'customer-bucket', region: 'eu-west-2', accessKeyId: 'customer-access', secretAccessKey: 'private-s3-secret', sessionToken: 'temporary' }),
    Modal({ tokenId: 'customer-modal', tokenSecret: 'private-modal-secret', operations: ['inspect'] }),
    E2B(), Daytona(),
  ] });
  assert.deepEqual(wire.config.bindings.map(b => b.provider), ['aws_s3', 'modal', 'e2b', 'daytona']);
  assert.deepEqual(wire.config.bindings[0].parameters, { bucket: 'customer-bucket', region: 'eu-west-2' });
  assert.equal(wire.credentials.length, 2);
  assert.equal(wire.credentials[0].value.secretAccessKey, 'private-s3-secret');
  assert.equal(wire.credentials[1].value.tokenSecret, 'private-modal-secret');
  assert.doesNotMatch(JSON.stringify(wire.config), /private-|customer-access|customer-modal|temporary/);
  assert.throws(() => AwsS3({ secret_access_key: 'misspelled' }), /Unknown aws_s3 option/);
});

test("model and managed tool declarations lower private admission separately from config", async () => {
  const client = new Brain("http://brain.test", "token", async request => {
    assert.deepEqual(await request.json(), { id: "customer/session", harness: "pi", config: { model: "test/model", tools: ["lookup"], bindings: [
      { alias: "records", provider: "data", operations: ["read"], parameters: { bucket: "one" } },
    ] }, model_credential: { api_key: "customer-key" }, credentials: [{ binding: "records", value: { token: "tool-key" } }] });
    return Response.json({ id: "session" });
  });
  await client.create({ id: "customer/session", harness: Pi(), model: Model("test/model", ApiKey("customer-key")), tools: [ManagedTool("lookup"),
    ManagedTool("data", { alias: "records", operations: ["read"], parameters: { bucket: "one" }, credential: { token: "tool-key" } }),
  ] });
  assert.deepEqual(CredentialReference("tenant-key"), { reference: "tenant-key" });
  await assert.rejects(client.create({ harness: Pi(), model: Model("test/model"), tools: [ManagedTool("lookup", { credential: "ignored" })] }), /require operations/);
});

test("an unsupported callback transport fails before registration", async () => {
  const brain = new Brain("http://brain.test", "token", async () => { assert.fail("invalid transport made a request"); });
  await assert.rejects(brain.create({
    harness: "pi", config: { model: "test/model", tools: [] }, browser_transport: "invalid",
    browser_tools: [{ name: "read", description: "Read", input_schema: { type: "object" }, run: () => null }],
  }), /unsupported runtime transport/);
});

test("unsafe requests are never retried and errors preserve identity", async () => {
  let count = 0;
  const client = new Brain("http://brain.test", "token", async () => {
    count++;
    return Response.json({ error: { code: "overloaded", message: "busy" }, request_id: "request" }, { status: 429 });
  });
  await assert.rejects(client.send("session", { type: "user.message", text: "hello" }), e => e instanceof BrainError && e.code === "overloaded" && e.requestId === "request");
  assert.equal(count, 1);
});

test("SSE handles split UTF-8 and comments without treating keepalives as events", async () => {
  const payload = new TextEncoder().encode(': keepalive\n\nevent: assistant.message\ndata: {"id":"one","type":"assistant.message","data":{"text":"你好"}}\n\n');
  const client = new Brain("http://brain.test", "token", async () => new Response(new ReadableStream({ start(controller) { for (const byte of payload) controller.enqueue(Uint8Array.of(byte)); controller.close(); } })));
  const events = []; for await (const event of client.observe("session")) events.push(event);
  assert.equal(events.length, 1); assert.equal(events[0].data.text, "你好");
});

test("concurrent event readers cancel their bodies on early return and parse failure without reconnecting", { timeout: 5000 }, async () => {
  const cancelled = new Set();
  let requests = 0;
  const client = new Brain("http://brain.test", "token", async target => {
    requests++;
    const id = new URL(target).pathname.split("/")[2];
    return new Response(new ReadableStream({
      start(controller) {
        const data = Number(id) % 2 === 0 ? JSON.stringify({ id }) : "not-json";
        controller.enqueue(new TextEncoder().encode(`data: ${data}\n\n`));
      },
      cancel() { cancelled.add(id); },
    }));
  });
  await Promise.all(Array.from({ length: 32 }, async (_, index) => {
    const consume = async () => {
      for await (const event of client.observe(String(index))) {
        assert.equal(event.id, String(index));
        break;
      }
    };
    if (index % 2 === 0) await consume();
    else await assert.rejects(consume(), SyntaxError);
  }));
  assert.equal(requests, 32);
  assert.equal(cancelled.size, 32);
  await client.dispose();
});

test("oversized event streams fail explicitly and release their body", async () => {
  let cancelled = 0, requests = 0;
  const client = new Brain("http://brain.test", "token", async () => {
    requests++;
    return new Response(new ReadableStream({
      start(controller) { controller.enqueue(new Uint8Array((4 << 20) + 1).fill(97)); },
      cancel() { cancelled++; },
    }));
  });
  await assert.rejects(async () => {
    for await (const event of client.observe("bounded")) assert.fail(`unexpected event: ${event.id}`);
  }, /event exceeds client limit/);
  assert.equal(cancelled, 1);
  assert.equal(requests, 1);
  await client.dispose();
});
