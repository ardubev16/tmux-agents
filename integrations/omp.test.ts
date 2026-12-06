// Tests for the omp extension against a fake pi and a stub main.sh. Run: node --test integrations/omp.test.ts
import assert from "node:assert/strict";
import { chmodSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { connect, type Socket } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { beforeEach, test } from "node:test";
import extension from "./omp.ts";

type Handler = (event: object, ctx: object) => unknown;
type Live = { text: string; thinking: boolean; thoughts: string; tool: string; streaming: boolean; queued: string[] };
type Tool = { execute(id: string, params: object, signal: unknown, onUpdate: unknown, ctx: object): Promise<unknown> };

let dir: string;
let log: string;

// tmux (only asked where main.sh is) and main.sh (logs its arguments) as stub scripts on PATH.
beforeEach(() => {
  dir = mkdtempSync(join(tmpdir(), "omp-test-"));
  log = join(dir, "calls");
  const main = join(dir, "main.sh");
  writeFileSync(main, `#!/bin/sh\necho "$*" >>'${log}'\n`);
  writeFileSync(join(dir, "tmux"), `#!/bin/sh\necho 'TMUX_AGENTS=${main}'\n`);
  chmodSync(main, 0o755);
  chmodSync(join(dir, "tmux"), 0o755);
  process.env.PATH = `${dir}:${process.env.PATH}`;
  process.env.TMUX_PANE = "%1";
  process.env.TMPDIR = dir; // a socket of its own per test
  delete (globalThis as { tmuxAgents?: unknown }).tmuxAgents; // the state an extension reload keeps
});

function calls(): string[] {
  try {
    return readFileSync(log, "utf8").trim().split("\n");
  } catch {
    return []; // main.sh never ran
  }
}

// load runs the extension against a fake pi; emit fires an event at its handlers, as omp would.
function load() {
  const handlers = new Map<string, Handler[]>();
  let tool: Tool | undefined;
  let draft = "half typed";
  extension({
    on: (event: string, handler: Handler) => handlers.set(event, [...(handlers.get(event) ?? []), handler]),
    registerTool: (t: Tool) => {
      tool = t;
    },
    typebox: { Type: { Object: (p: object) => p, String: (o?: object) => o ?? {}, Optional: (s: unknown) => s } },
  });
  const ctx = {
    hasUI: true,
    sessionManager: { getSessionFile: () => "/sessions/s.jsonl" },
    ui: { getEditorText: () => draft, setEditorText: (text: string) => (draft = text) },
  };
  const emit = (event: string, e: object = {}, c: object = ctx) => (handlers.get(event) ?? []).map((h) => h(e, c));
  return { emit, socket: join(dir, `tmux-agents-${process.pid}.sock`), tool: () => tool, draft: () => draft };
}

// connectWhenListening connects to the agent's socket, retrying on the next turn of the event loop until the
// extension's server listens (it starts listening asynchronously).
async function connectWhenListening(socket: string) {
  for (;;) {
    const { promise, resolve } = Promise.withResolvers<Socket | undefined>();
    const conn = connect(socket, () => resolve(conn));
    conn.once("error", () => resolve(undefined));
    const connected = await promise;
    if (connected) return connected;
    await new Promise((r) => setImmediate(r));
  }
}

// request sends one line to the agent's socket and resolves with its one-line reply.
async function request(socket: string, line: string): Promise<unknown> {
  const conn = await connectWhenListening(socket);
  const { promise, resolve } = Promise.withResolvers<unknown>();
  let reply = "";
  conn.setEncoding("utf8");
  conn.on("data", (chunk: string) => (reply += chunk));
  conn.on("end", () => resolve(JSON.parse(reply)));
  conn.write(`${line}\n`);
  return promise;
}

// subscribe streams snapshots; next resolves with the first one arriving after the call.
async function subscribe(socket: string) {
  const conn = await connectWhenListening(socket);
  let last: Live | undefined;
  let waiting: ((live: Live) => void) | undefined;
  let buffer = "";
  conn.setEncoding("utf8");
  conn.on("data", (chunk: string) => {
    buffer += chunk;
    for (let end = buffer.indexOf("\n"); end >= 0; end = buffer.indexOf("\n")) {
      last = JSON.parse(buffer.slice(0, end));
      buffer = buffer.slice(end + 1);
      waiting?.(last as Live);
      waiting = undefined;
    }
  });
  const next = () => {
    const { promise, resolve } = Promise.withResolvers<Live>();
    waiting = resolve;
    return promise;
  };
  const first = next();
  conn.write('{"op":"subscribe"}\n');
  await first; // the current state, sent on subscribing
  return { next, last: () => last as Live, close: () => conn.destroy() };
}

test("reports the session and each state change to main.sh", () => {
  const { emit, socket } = load();
  emit("session_start");
  emit("agent_start");
  emit("tool_execution_start", { toolName: "ask" });
  emit("tool_execution_end", { toolName: "ask" });
  emit("agent_end");
  emit("session_shutdown");
  assert.deepEqual(calls(), [
    `session /sessions/s.jsonl ${socket}`,
    "state working",
    "state blocked", // the ask tool waits for the user
    "state working",
    "state done",
    "state clear",
  ]);
});

test("subagents run in the same pane without a UI: they report nothing", () => {
  const { emit } = load();
  emit("agent_start", {}, { hasUI: false });
  emit("agent_end", {}, { hasUI: false });
  assert.deepEqual(calls(), []);
});

// A snapshot that never comes fails the test at the timeout instead of hanging the run.
test("streams the reply and the prompts queued while the agent runs", { timeout: 5000 }, async (t) => {
  const { emit, socket } = load();
  const sub = await subscribe(socket);
  t.after(sub.close); // also when an assertion fails: the agent's end of it would keep the run alive
  emit("agent_start");
  emit("input", { text: "/model" }); // slash commands run right away: never queued
  for (const text of ["fix the tests", "tests"]) {
    const update = sub.next();
    emit("input", { text });
    await update;
  }
  assert.deepEqual(sub.last().queued, ["fix the tests", "tests"]);

  let update = sub.next();
  emit("message_update", {
    message: {
      role: "assistant",
      content: [
        { type: "thinking", thinking: "hmm" },
        { type: "text", text: "on it" },
      ],
    },
  });
  assert.deepEqual(await update, { ...sub.last(), text: "on it", thoughts: "hmm", thinking: false, streaming: true });

  // Delivered prompts leave the queue; one that contains another queued prompt clears only itself.
  update = sub.next();
  emit("before_agent_start", { prompt: "fix the tests" });
  assert.deepEqual((await update).queued, ["tests"]);
  update = sub.next();
  emit("message_end", { message: { role: "user", content: [{ type: "text", text: "tests" }] } });
  assert.deepEqual((await update).queued, []);

  update = sub.next();
  emit("message_end", { message: { role: "assistant" } });
  assert.equal((await update).streaming, false);
});

test("the socket reads and writes the prompt draft", { timeout: 5000 }, async () => {
  const { socket, emit, draft } = load();
  emit("session_start"); // the session's UI is what the draft is read from
  assert.deepEqual(await request(socket, '{"op":"get_draft"}'), { draft: "half typed" });
  assert.deepEqual(await request(socket, '{"op":"set_draft","text":"new draft"}'), { ok: true });
  assert.equal(draft(), "new draft");
  assert.deepEqual(await request(socket, '{"op":"nope"}'), { error: "unknown op" });
  assert.deepEqual(await request(socket, "{not json"), { error: "bad request" });
});

test("asks the agent for its status every turn, which the tool passes to main.sh", async () => {
  const { emit, tool } = load();
  const [asString] = emit("before_agent_start", { systemPrompt: "base" });
  assert.match(JSON.stringify(asString), /^\{"systemPrompt":"base\\n\\nThe user follows .*tmux_status/);
  const [asArray] = emit("before_agent_start", { systemPrompt: ["base"] });
  assert.match(JSON.stringify(asArray), /^\{"systemPrompt":\["base","The user follows .*tmux_status.*"\]\}$/);

  await tool()?.execute("id", { doing: "fixing the bug", needs: "a name" }, undefined, undefined, { hasUI: true });
  await tool()?.execute("id", { doing: "subagent work" }, undefined, undefined, { hasUI: false });
  assert.deepEqual(calls(), ["status fixing the bug a name"]);
});
