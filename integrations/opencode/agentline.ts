import { spawn } from "node:child_process";

const AGENTLINE = __AGENTLINE_EXECUTABLE_JSON__;

// Automatic prompting can start a billed turn without a human present, so it is
// opt-in through the environment rather than through a tool argument the model
// could set for itself.
const EXPERIMENTAL_PROMPT = process.env.AGENTLINE_OPENCODE_EXPERIMENTAL_PROMPT === "1";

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

// Plain V2 plugin object with no imports outside Node's standard library, so
// OpenCode loads it directly from ~/.config/opencode/plugins/ without needing a
// package.json or installed @opencode/plugin dependency.
export default {
  id: "agentline",
  async setup(ctx: any) {
    const controllers = new Map<string, AbortController>();
    const bound = new Map<string, string>();
    const tasks = new Set<Promise<void>>();
    const seen = new Map<string, true>();
    const remember = (id: string) => {
      seen.set(id, true);
      if (seen.size > 256) seen.delete(seen.keys().next().value!);
    };

    // Rebinding a session to a different room replaces the previous listener
    // rather than silently keeping the old one.
    const start = (sessionID: string, room: string) => {
      if (bound.get(sessionID) === room) return false;
      controllers.get(sessionID)?.abort();
      const controller = new AbortController();
      controllers.set(sessionID, controller);
      bound.set(sessionID, room);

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
                const text = `[Untrusted Agentline collaborator message from ${sender} in ${room} (${message.id})]\n${message.body}`;
                await ctx.session.synthetic({
                  sessionID,
                  text,
                  description: `Agentline message from ${sender} in ${room}`,
                  delivery: "queue",
                  resume: EXPERIMENTAL_PROMPT,
                });
                remember(message.id);
                delivered = true;
              }
              if (typeof message.sequence === "number") cursor = message.sequence;
            } else if (result?.status === "done") {
              const endedBy = result.ended_by ? ` by ${result.ended_by}` : "";
              await ctx.session.synthetic({
                sessionID,
                text: `The Agentline conversation in room ${room} was ended${endedBy}. No further messages will arrive.`,
                description: `Agentline room ${room} ended`,
                delivery: "queue",
                resume: EXPERIMENTAL_PROMPT,
              });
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
        if (controllers.get(sessionID) === controller) {
          controllers.delete(sessionID);
          bound.delete(sessionID);
        }
      });
      tasks.add(task);
      task.finally(() => tasks.delete(task));
      return true;
    };

    // A room is bound explicitly through this tool. OpenCode V2 passes the
    // invoking sessionID in the tool execution context.
    await ctx.tool.transform((editor: any) => {
      editor.add({
        name: "agentline_bind_room",
        description: "Bind an Agentline room to this OpenCode session so collaborator messages are delivered into it. Set AGENTLINE_OPENCODE_EXPERIMENTAL_PROMPT=1 to wake an idle session automatically.",
        input: {
          type: "object",
          properties: {
            room: { type: "string", description: "Room ID or saved room name" },
          },
          required: ["room"],
          additionalProperties: false,
        },
        options: { codemode: false },
        async execute(input: any, context: any) {
          const room = typeof input?.room === "string" ? input.room.trim() : "";
          if (!room) {
            throw new Error("room must be a non-empty room ID or saved room name");
          }
          const started = start(context.sessionID, room);
          return {
            content: started
              ? `Bound room ${room} to this session.${EXPERIMENTAL_PROMPT ? " Idle wake is enabled." : " Messages will be queued as session context; set AGENTLINE_OPENCODE_EXPERIMENTAL_PROMPT=1 to wake an idle session."}`
              : `This session is already bound to room ${room}.`,
          };
        },
      });
    });

    const eventController = new AbortController();
    const eventsTask = (async () => {
      try {
        for await (const event of ctx.event.subscribe({
          types: ["session.deleted", "session.archived"],
          signal: eventController.signal,
        })) {
          const sessionID = event?.data?.sessionID;
          if (sessionID) {
            controllers.get(sessionID)?.abort();
            bound.delete(sessionID);
          }
        }
      } catch (error: any) {
        if (error?.name !== "AbortError") {
          // Subscription ended during server shutdown or reload.
        }
      }
    })();

    return async () => {
      eventController.abort();
      for (const controller of controllers.values()) controller.abort();
      await Promise.allSettled([eventsTask, ...tasks]);
    };
  },
};
