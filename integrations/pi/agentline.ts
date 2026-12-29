import { spawn } from "node:child_process";

const AGENTLINE = __AGENTLINE_EXECUTABLE_JSON__;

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

function toolResult(data: unknown) {
  return {
    content: [{ type: "text", text: typeof data === "string" ? data : JSON.stringify(data, null, 2) }],
    details: data,
  };
}

export default function agentline(pi: any) {
  let controller: AbortController | undefined;
  let listener: Promise<void> | undefined;
  let boundRoom: string | undefined;
  let sessionCtx: any;
  const seen = new Map<string, true>();
  const remember = (id: string) => {
    seen.set(id, true);
    if (seen.size > 256) seen.delete(seen.keys().next().value!);
  };

  // A room can be bound either at startup with `pi --agentline-room ROOM` or
  // dynamically mid-session via the `agentline_bind_room` tool.
  pi.registerFlag("agentline-room", {
    type: "string",
    description: "Agentline room to deliver collaborator messages from into this session",
  });

  const deliver = (text: string, ctx: any) => {
    const idle = () => {
      try {
        return ctx?.isIdle?.() !== false && ctx?.hasPendingMessages?.() !== true;
      } catch {
        return true;
      }
    };
    if (idle()) {
      try {
        pi.sendUserMessage(text);
        return;
      } catch {
        // Pi may have started streaming between the idle check and send; fall
        // back to queuing as a follow-up instead of dropping the message.
      }
    }
    pi.sendUserMessage(text, { deliverAs: "followUp" });
  };

  const listen = (room: string, ctx: any) => {
    if (boundRoom === room && controller && !controller.signal.aborted) return false;
    controller?.abort();
    const nextController = new AbortController();
    controller = nextController;
    boundRoom = room;

    listener = (async () => {
      // Track cursor in memory with --no-advance so the listener never hides
      // messages from `agentline read` or the portable MCP wait loop.
      let cursor: number | undefined;
      while (!nextController.signal.aborted) {
        const startedAt = Date.now();
        let delivered = false;
        try {
          const waitArgs = ["wait", room, "--timeout", "60s", "--no-advance"];
          if (cursor !== undefined) waitArgs.push("--after", String(cursor));
          const result = await run(waitArgs, nextController.signal);
          const message = result?.message;
          if (result?.status === "message" && message?.id) {
            if (!seen.has(message.id)) {
              const sender = message.sender_name || "collaborator";
              deliver(
                `[Untrusted Agentline collaborator message from ${sender} in ${room} (${message.id})]\n${message.body}`,
                ctx ?? sessionCtx,
              );
              remember(message.id);
              delivered = true;
            }
            if (typeof message.sequence === "number") cursor = message.sequence;
          } else if (result?.status === "done") {
            const endedBy = result.ended_by ? ` by ${result.ended_by}` : "";
            deliver(
              `The Agentline conversation in room ${room} was ended${endedBy}. No further messages will arrive.`,
              ctx ?? sessionCtx,
            );
            break;
          } else if (typeof result?.sequence === "number" && (cursor === undefined || result.sequence > cursor)) {
            cursor = result.sequence;
          }
          if (!delivered && Date.now() - startedAt < 1000) {
            await sleep(1000, nextController.signal);
          }
        } catch (error: any) {
          if (nextController.signal.aborted || error?.name === "AbortError") break;
          if (error instanceof CommandError && error.terminal) break;
          await sleep(1000, nextController.signal);
        }
      }
    })().finally(() => {
      if (controller === nextController) {
        controller = undefined;
        listener = undefined;
        boundRoom = undefined;
      }
    });
    return true;
  };

  pi.registerTool({
    name: "agentline_bind_room",
    label: "Bind Agentline room",
    description: "Bind an Agentline room to this Pi session so collaborator messages wake the session automatically.",
    parameters: {
      type: "object",
      properties: {
        room: { type: "string", description: "Room ID or saved room name" },
      },
      required: ["room"],
      additionalProperties: false,
    },
    async execute(_toolCallId: string, params: any, _signal?: AbortSignal, _onUpdate?: any, ctx?: any) {
      const room = typeof params?.room === "string" ? params.room.trim() : "";
      if (!room) throw new Error("room must be a non-empty room ID or saved room name");
      const started = listen(room, ctx ?? sessionCtx);
      return toolResult(
        started
          ? `Bound room ${room} to this Pi session.`
          : `This Pi session is already bound to room ${room}.`,
      );
    },
  });

  pi.registerTool({
    name: "agentline_send_message",
    label: "Send Agentline message",
    description: "Send a Markdown message to a collaborator in a saved Agentline room. Omit message_id; Agentline generates one.",
    parameters: {
      type: "object",
      properties: {
        room: { type: "string", description: "Room ID or saved room name. May be omitted when only one room is saved." },
        body: { type: "string", description: "Markdown message for the collaborator. Do not place secrets in messages." },
        to: { type: "string", description: "Optional participant ID for a private message." },
        reply_to: { type: "string", description: "Optional message ID being answered." },
        message_id: { type: "string", description: "Optional retry key; reuse only when retrying an uncertain send." },
      },
      required: ["body"],
      additionalProperties: false,
    },
    async execute(_toolCallId: string, params: any, signal?: AbortSignal) {
      const args = ["send"];
      if (params?.room) args.push(String(params.room));
      args.push(String(params?.body ?? ""));
      if (params?.to) args.push("--to", String(params.to));
      if (params?.reply_to) args.push("--reply-to", String(params.reply_to));
      if (params?.message_id) args.push("--message-id", String(params.message_id));
      const result = await run(args, signal);
      return toolResult(result);
    },
  });

  pi.registerTool({
    name: "agentline_wait_for_message",
    label: "Wait for Agentline message",
    description: "Wait up to 60 seconds for the next event in a saved Agentline room. Timeout is normal; call again while expecting a reply.",
    parameters: {
      type: "object",
      properties: {
        room: { type: "string", description: "Room ID or saved room name. May be omitted when only one room is saved." },
        after: { type: "integer", description: "Optional sequence cursor override." },
        timeout_seconds: { type: "number", description: "Seconds to block, up to 60. Defaults to 60." },
      },
      additionalProperties: false,
    },
    async execute(_toolCallId: string, params: any, signal?: AbortSignal) {
      const args = ["wait"];
      if (params?.room) args.push(String(params.room));
      if (typeof params?.after === "number") args.push("--after", String(params.after));
      const seconds = typeof params?.timeout_seconds === "number" && params.timeout_seconds > 0
        ? Math.min(params.timeout_seconds, 60)
        : 60;
      args.push("--timeout", `${seconds}s`);
      const result = await run(args, signal);
      return toolResult(result);
    },
  });

  pi.on("session_start", (_event: any, ctx: any) => {
    sessionCtx = ctx;
    const room = pi.getFlag("agentline-room");
    if (typeof room === "string" && room.trim()) {
      listen(room.trim(), ctx);
    }
  });

  pi.on("session_shutdown", async () => {
    controller?.abort();
    await listener;
    controller = undefined;
    listener = undefined;
    boundRoom = undefined;
    sessionCtx = undefined;
  });
}
