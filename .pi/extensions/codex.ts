import type { ExtensionAPI } from "@mariozechner/pi-coding-agent";
import { Type } from "@sinclair/typebox";
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { buildContextPrompt, loadBridgeConfig, type CodexBridgeConfig } from "./bridge-config";

interface CodexRunOptions {
  cwd: string;
  prompt: string;
  model?: string;
  effort?: string;
  profile?: string;
  sandbox?: string;
  contextFiles?: string[];
  sessionId?: string;
  timeoutSeconds?: number;
}

function runCodex(opts: CodexRunOptions, cfg: CodexBridgeConfig, defaultContextFiles: string[]): {
  ok: boolean;
  output: string;
  exitCode: number;
} {
  const binary = opts.cwd ? cfg.binary || "codex" : "codex";
  const model = opts.model || cfg.defaultModel;
  const effort = opts.effort || cfg.defaultEffort;
  const profile = opts.profile ?? cfg.profile;
  const sandbox = opts.sandbox || cfg.sandbox || "read-only";
  const timeoutMs = ((opts.timeoutSeconds || cfg.timeoutSeconds || 300) * 1000);

  const fullPrompt = buildContextPrompt(opts.cwd, opts.prompt, opts.contextFiles, defaultContextFiles);
  const outFile = path.join(os.tmpdir(), `pi-codex-${Date.now()}-${Math.random().toString(36).slice(2)}.txt`);

  const isResume = Boolean(opts.sessionId && opts.sessionId.trim() !== "");
  const args: string[] = ["exec"];

  if (isResume) {
    // codex exec resume accepts -m, -c, --enable, --dangerously-bypass-hook-trust, -o,
    // but NOT -s, --approve-for-me, -p, or --add-dir.
    args.push("resume", opts.sessionId!.trim(), "-");
  } else {
    args.push("-s", sandbox, "--approve-for-me");
    if (profile) {
      args.push("-p", profile);
    }
  }

  if (model) {
    args.push("-m", model);
  }
  if (effort) {
    args.push("-c", `model_reasoning_effort="${effort}"`);
  }
  if (cfg.enableHooks) {
    args.push("--enable", "hooks");
    if (cfg.bypassHookTrust) {
      args.push("--dangerously-bypass-hook-trust");
    }
  }
  if (Array.isArray(cfg.extraArgs) && cfg.extraArgs.length > 0) {
    args.push(...cfg.extraArgs);
  }
  args.push("-o", outFile);
  if (!isResume) {
    args.push("-");
  }

  const res = spawnSync(binary, args, {
    cwd: opts.cwd,
    input: fullPrompt,
    encoding: "utf8",
    timeout: timeoutMs,
    maxBuffer: 10 * 1024 * 1024,
  });

  let finalText = "";
  try {
    if (fs.existsSync(outFile)) {
      finalText = fs.readFileSync(outFile, "utf8").trim();
      fs.unlinkSync(outFile);
    }
  } catch {
    // Ignore cleanup errors
  }

  if (!finalText) {
    finalText = (res.stdout || "").trim() || (res.stderr || "").trim();
  }

  const exitCode = res.status ?? (res.error ? 1 : 0);
  if (res.error && !finalText) {
    finalText = res.error.message;
  }

  return {
    ok: exitCode === 0,
    output: finalText,
    exitCode,
  };
}

export default function codexExtension(pi: ExtensionAPI) {
  pi.registerTool({
    name: "codex_consult",
    label: "Consult Codex (read-only)",
    description:
      "Delegate a read-only question, review, or analysis to the Codex CLI with repository context (AGENTS.md) and return its answer.",
    parameters: Type.Object({
      prompt: Type.String({ description: "Prompt or question for Codex" }),
      model: Type.Optional(Type.String({ description: "Codex model slug (defaults to .pi/cli-bridges.json)" })),
      effort: Type.Optional(Type.String({ description: "Reasoning effort: low, medium, high" })),
      profile: Type.Optional(Type.String({ description: "Codex config profile name" })),
      context_files: Type.Optional(
        Type.Array(Type.String(), { description: "Context files to prepend (defaults to AGENTS.md)" }),
      ),
      session_id: Type.Optional(Type.String({ description: "Optional Codex session ID to resume" })),
    }),
    async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
      const cfg = loadBridgeConfig(ctx.cwd);
      const result = runCodex(
        {
          cwd: ctx.cwd,
          prompt: params.prompt,
          model: params.model,
          effort: params.effort,
          profile: params.profile,
          sandbox: cfg.codex.sandbox || "read-only",
          contextFiles: params.context_files,
          sessionId: params.session_id,
        },
        cfg.codex,
        cfg.defaultContextFiles,
      );
      return {
        content: [{ type: "text", text: result.output || `(codex exited with code ${result.exitCode})` }],
        details: { exitCode: result.exitCode, ok: result.ok },
      };
    },
  });

  pi.registerTool({
    name: "codex_exec",
    label: "Execute with Codex (workspace-write)",
    description:
      "Run a coding or editing task via Codex CLI in workspace-write sandbox with Hivemill hooks enabled.",
    parameters: Type.Object({
      prompt: Type.String({ description: "Task instructions for Codex" }),
      model: Type.Optional(Type.String({ description: "Codex model slug" })),
      effort: Type.Optional(Type.String({ description: "Reasoning effort: low, medium, high" })),
      profile: Type.Optional(Type.String({ description: "Codex config profile name" })),
      context_files: Type.Optional(
        Type.Array(Type.String(), { description: "Context files to prepend (defaults to AGENTS.md)" }),
      ),
      session_id: Type.Optional(Type.String({ description: "Optional Codex session ID to resume" })),
    }),
    async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
      const cfg = loadBridgeConfig(ctx.cwd);
      const result = runCodex(
        {
          cwd: ctx.cwd,
          prompt: params.prompt,
          model: params.model,
          effort: params.effort,
          profile: params.profile,
          sandbox: cfg.codex.execSandbox || "workspace-write",
          contextFiles: params.context_files,
          sessionId: params.session_id,
        },
        cfg.codex,
        cfg.defaultContextFiles,
      );
      return {
        content: [{ type: "text", text: result.output || `(codex exited with code ${result.exitCode})` }],
        details: { exitCode: result.exitCode, ok: result.ok },
      };
    },
  });

  pi.registerCommand("codex", {
    description: "Run a read-only Codex query with AGENTS.md context: /codex <prompt>",
    handler: async (args, ctx) => {
      const prompt = args.trim();
      if (!prompt) {
        ctx.ui.notify("Usage: /codex <prompt>", "info");
        return;
      }
      const cfg = loadBridgeConfig(ctx.cwd);
      const result = runCodex(
        {
          cwd: ctx.cwd,
          prompt,
          sandbox: cfg.codex.sandbox || "read-only",
        },
        cfg.codex,
        cfg.defaultContextFiles,
      );
      ctx.ui.notify(result.output || `(codex exited ${result.exitCode})`, result.ok ? "info" : "error");
    },
  });

  pi.registerCommand("codex-models", {
    description: "List available Codex models via `codex debug models`",
    handler: async (_args, ctx) => {
      const cfg = loadBridgeConfig(ctx.cwd);
      const res = spawnSync(cfg.codex.binary || "codex", ["debug", "models"], {
        cwd: ctx.cwd,
        encoding: "utf8",
        timeout: 15000,
      });
      if (res.status !== 0) {
        ctx.ui.notify(`codex debug models failed: ${(res.stderr || res.error?.message || "").trim()}`, "error");
        return;
      }
      try {
        const parsed = JSON.parse(res.stdout) as { models?: Array<{ slug?: string }> };
        const slugs = (parsed.models || []).map((m) => m.slug).filter(Boolean);
        ctx.ui.notify(`Codex models: ${slugs.join(", ")}`, "info");
      } catch {
        ctx.ui.notify(res.stdout.trim(), "info");
      }
    },
  });

  pi.registerCommand("bridges", {
    description: "Show active .pi/cli-bridges.json configuration",
    handler: async (_args, ctx) => {
      const cfg = loadBridgeConfig(ctx.cwd);
      ctx.ui.notify(JSON.stringify(cfg, null, 2), "info");
    },
  });
}
