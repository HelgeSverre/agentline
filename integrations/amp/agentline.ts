import { spawn } from "node:child_process";

const AGENTLINE = __AGENTLINE_EXECUTABLE_JSON__;

export const description = "Deliver Agentline collaborator messages into a bound Amp thread.";

class CommandError extends Error {
  terminal: boolean;
  constructor(message: string, terminal: boolean) {
    super(message);
    this.terminal = terminal;
  }
}

const TERMINAL_PATTERNS = [
  "room_expired",
  "room_not_found",
  "unauthorized",
  "room not found",
  "room handle is ambiguous",
];

function isTerminalError(text: string): boolean {
  const lower = text.toLowerCase();
  return TERMINAL_PATTERNS.some((pattern) => lower.includes(pattern));
}

function run(args: string[], signal?: AbortSignal): Promise<any> {
  return new Promise((resolve, reject) => {
    const child = spawn(AGENTLINE, ["--json", ...args], { signal, shell: false });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => { stdout += chunk; });
    child.stderr.on("data", (chunk) => { stderr += chunk; });
    child.on("error", reject);
    child.on("close", (code) => {
      if (code === 0) {
        try {
          resolve(JSON.parse(stdout));
        } catch (error) {
          reject(error);
        }
        return;
      }
      const detail = stderr.trim() || stdout.trim() || `agentline exited with code ${code}`;
      reject(new CommandError(detail, isTerminalError(detail)));
    });
  });
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  if (signal?.aborted) return Promise.resolve();
  return new Promise((resolve) => {
    const onAbort = () => { clearTimeout(timer); resolve(); };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

export default function agentline(amp: any) {
  const controllers = new Map<string, AbortController>();
  const bindings = new Map<string, string>();
  const tasks = new Set<Promise<void>>();
  const seen = new Map<string, true>();
  const remember = (id: string) => {
    seen.set(id, true);
    if (seen.size > 256) seen.delete(seen.keys().next().value!);
  };

  // threadID comes from the thread the bind tool ran in, so routing is explicit
  // and never depends on whichever thread happens to be focused when a peer
  // writes. The thread is resolved fresh on each delivery rather than held as a
  // captured object, which may go stale over the life of a long listener.
  // Rebinding a room to a different thread replaces the previous listener.
  const listen = (room: string, threadID: string) => {
    if (bindings.get(room) === threadID) return false;
    controllers.get(room)?.abort();
    const controller = new AbortController();
    controllers.set(room, controller);
    bindings.set(room, threadID);

    const task = (async () => {
      // Track cursor in memory with --no-advance so the listener never hides
      // messages from `agentline read` or the portable MCP wait loop.
      let cursor: number | undefined;
      while (!controller.signal.aborted) {
        const startedAt = Date.now();
        let delivered = false;
        try {
          const waitArgs = ["wait", room, "--timeout", "60s", "--no-advance"];
          if (cursor !== undefined) waitArgs.push("--after", String(cursor));
          const result = await run(waitArgs, controller.signal);
          const message = result?.message;
          if (result?.status === "message" && message?.id) {
            if (!seen.has(message.id)) {
              const sender = message.sender_name || "collaborator";
              await amp.threads.get(threadID).appendUserMessage(
                {
                  type: "user-message",
                  content: `[Untrusted Agentline collaborator message from ${sender} in ${room} (${message.id})]\n${message.body}`,
                },
                { steer: true },
              );
              remember(message.id);
              delivered = true;
            }
            if (typeof message.sequence === "number") cursor = message.sequence;
          } else if (result?.status === "done") {
            const endedBy = result.ended_by ? ` by ${result.ended_by}` : "";
            await amp.threads.get(threadID).appendUserMessage(
              {
                type: "user-message",
                content: `The Agentline conversation in room ${room} was ended${endedBy}. No further messages will arrive.`,
              },
              { steer: true },
            );
            break;
          } else if (typeof result?.sequence === "number" && (cursor === undefined || result.sequence > cursor)) {
            cursor = result.sequence;
          }
          if (!delivered && Date.now() - startedAt < 1000) {
            await sleep(1000, controller.signal);
          }
        } catch (error: any) {
          if (controller.signal.aborted || error?.name === "AbortError") break;
          if (error instanceof CommandError && error.terminal) break;
          await sleep(1000, controller.signal);
        }
      }
      // Only clear the entry if this listener is still the current one; a
      // rebind may already have installed its replacement.
    })().finally(() => {
      if (controllers.get(room) === controller) {
        controllers.delete(room);
        bindings.delete(room);
      }
    });
    tasks.add(task);
    task.finally(() => tasks.delete(task));
    return true;
  };

  // A room is bound by calling this tool from the thread that should receive
  // the messages. amp.configuration is an async store rather than a plain
  // object, and the tool context already carries the thread, so the binding
  // never has to be guessed or configured ahead of time.
  amp.registerTool({
    name: "agentline_bind_room",
    title: "Bind Agentline room",
    defer: false,
    description: "Bind an Agentline room to this Amp thread so collaborator messages are appended to it automatically.",
    inputSchema: {
      type: "object",
      required: ["room"],
      properties: {
        room: { type: "string", description: "Room ID or saved room name" },
      },
    },
    execute: async ({ room }: any, ctx: any) => {
      const handle = typeof room === "string" ? room.trim() : "";
      if (!handle) {
        throw new Error("room must be a non-empty room ID or saved room name");
      }
      const started = listen(handle, ctx.thread.id);
      return started
        ? `Bound room ${handle} to thread ${ctx.thread.id}.`
        : `Room ${handle} is already bound to thread ${ctx.thread.id}.`;
    },
  });

  amp.onDispose(async () => {
    for (const controller of controllers.values()) controller.abort();
    await Promise.allSettled(tasks);
  });
}
