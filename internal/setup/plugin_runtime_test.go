package setup

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HelgeSverre/agentline/internal/client"
	"github.com/HelgeSverre/agentline/internal/model"
)

// TestPluginsAreValidTypeScript parses each rendered plugin with Node's type
// stripper and ESM syntax checker. It catches syntax breakage and unsubstituted
// templates, which is otherwise invisible: nothing in the Go build compiles
// these files.
func TestPluginsAreValidTypeScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping plugin syntax check")
	}
	// Node 24's `node --check` validates JavaScript only and rejects TypeScript
	// syntax directly, so strip types via `node:module` first and syntax-check
	// the resulting ES module. Fall back to `--experimental-strip-types --check`
	// on older Node builds without `stripTypeScriptTypes`.
	const checkScript = `
const fs = require("node:fs");
const mod = require("node:module");
const { execFileSync } = require("node:child_process");
const file = process.argv[1];
if (typeof mod.stripTypeScriptTypes === "function") {
  const stripped = mod.stripTypeScriptTypes(fs.readFileSync(file, "utf8"));
  execFileSync(process.execPath, ["--input-type=module", "--check"], {
    input: stripped,
    stdio: ["pipe", "inherit", "inherit"],
  });
} else {
  execFileSync(process.execPath, ["--experimental-strip-types", "--check", file], {
    stdio: "inherit",
  });
}
`
	dir := t.TempDir()
	for _, target := range []string{"amp", "pi", "opencode"} {
		t.Run(target, func(t *testing.T) {
			adapter, ok := nativeAdapterFor(target)
			if !ok || adapter.source == "" {
				t.Fatalf("%s has no plugin source", target)
			}
			rendered := renderPlugin(adapter.source, "/usr/local/bin/agentline")
			if strings.Contains(rendered, "__AGENTLINE_") {
				t.Fatalf("%s plugin has unsubstituted template placeholder", target)
			}
			path := filepath.Join(dir, target+".ts")
			if err := os.WriteFile(path, []byte(rendered), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(node, "-e", checkScript, path).CombinedOutput()
			if err != nil {
				t.Fatalf("%s plugin does not parse: %v\n%s", target, err, out)
			}
		})
	}
}

// TestPluginsBindThroughDocumentedHostAPIs pins each plugin to a host API that
// exists. A binding read from a config path the host never populates leaves the
// listener unstarted and raises no error anywhere, and nothing else in the build
// compiles these files.
func TestPluginsBindThroughDocumentedHostAPIs(t *testing.T) {
	required := map[string][]string{
		// Pi supports both startup flag binding and dynamic mid-session binding,
		// and requires { content, details } tool results.
		"pi": {`pi.registerFlag("agentline-room"`, `pi.getFlag("agentline-room")`, `agentline_bind_room`, `ctx?.isIdle?.()`, `details:`},
		// OpenCode V2 plugins default-export { id, setup(ctx) } with no external
		// package imports so standalone files load without node_modules, and use
		// ctx.tool.transform, ctx.session.synthetic, and ctx.event.subscribe.
		"opencode": {`export default {`, `id: "agentline"`, `async setup(ctx`, `ctx.tool.transform(`, `agentline_bind_room`, `context.sessionID`, `ctx.session.synthetic(`, `ctx.event.subscribe(`, `event?.data?.sessionID`},
		// Amp uses graduated top-level amp.threads, returns string PluginToolResult,
		// and sets defer: false so the bind tool is directly discoverable.
		"amp": {`export const description`, `agentline_bind_room`, `defer: false`, `ctx.thread.id`, `amp.threads.get(threadID)`},
	}
	forbidden := map[string][]string{
		"pi":       {`ctx?.config?.agentline`, `pi.isStreaming`, `required: ["room", "body", "message_id"]`},
		"opencode": {`info?.agentline`, `@opencode-ai/plugin`, `client.session.message`, `event.properties.info.id`},
		// Amp PluginToolResult is string | content-block array, not MCP's { content: [...] }.
		"amp": {`amp.configuration?.agentline`, `required: ["room", "thread"]`, `return { content: [{ type: "text"`},
	}
	for target, fragments := range required {
		adapter, _ := nativeAdapterFor(target)
		for _, fragment := range fragments {
			if !strings.Contains(adapter.source, fragment) {
				t.Errorf("%s plugin lost its documented binding %q", target, fragment)
			}
		}
		for _, fragment := range forbidden[target] {
			if strings.Contains(adapter.source, fragment) {
				t.Errorf("%s plugin uses %q, which the host never populates", target, fragment)
			}
		}
	}
}

// TestPluginCLIContract pins the exact `agentline --json wait` fields every
// plugin reads. The plugins are not compiled by the Go build, so a change to
// this output shape would otherwise break them silently.
func TestPluginCLIContract(t *testing.T) {
	for _, target := range []string{"amp", "pi", "opencode"} {
		adapter, _ := nativeAdapterFor(target)
		source := adapter.source
		for _, fragment := range []string{
			`"--json"`,           // every invocation asks for machine-readable output
			`"wait", room`,       // positional room handle
			`"--timeout", "60s"`, // bounded waits only
			`"--no-advance"`,     // never clobber the user's shared cursor on disk
			`"--after"`,          // track per-listener cursor in memory
			`result?.status === "message"`,
			`result?.status === "done"`,
			`message?.id`,
			`message.body`,
		} {
			if !strings.Contains(source, fragment) {
				t.Errorf("%s plugin no longer contains %s", target, fragment)
			}
		}
	}

	// The fields above must exist in the CLI's own wait payload.
	var payload map[string]json.RawMessage
	encoded, err := json.Marshal(client.WaitResult{Status: "message", Message: &model.Message{ID: "m1", Body: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"status", "message"} {
		if _, ok := payload[field]; !ok {
			t.Fatalf("agentline --json wait no longer emits %q: %s", field, encoded)
		}
	}
	var message map[string]json.RawMessage
	if err := json.Unmarshal(payload["message"], &message); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"id", "body"} {
		if _, ok := message[field]; !ok {
			t.Fatalf("agentline --json wait message no longer emits %q: %s", field, payload["message"])
		}
	}
}
