import type { ExtensionAPI } from "@mariozechner/pi-coding-agent";
import { Type } from "@sinclair/typebox";
import { execFileSync, spawn } from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import { loadBridgeConfig } from "./bridge-config";

interface AgyRunOptions {
  prompt: string;
  cwd: string;
  model?: string;
  effort?: string;
  mode: "plan" | "auto";
  sandbox?: boolean;
  addDirs?: string[];
  conversationId?: string;
  jsonSchema?: string;
  guardRole?: string;
  signal?: AbortSignal;
  onUpdate?: (text: string) => void;
}

interface AgyResult {
  text: string;
  conversationId?: string;
  rawStdout: string;
}

/** Last agy planning state shared by agy-router and agy_exec in one process. */
export interface AgySessionState {
  conversationId?: string;
  lastPlan?: string;
  lastModel?: string;
}

export const agySessionState: AgySessionState = {};

function parseAgyOutput(raw: string): { text: string; conversationId?: string } {
  const trimmed = raw.trim();
  if (!trimmed) return { text: "" };
  try {
    const doc = JSON.parse(trimmed);
    const conv = doc.conversationId || doc.conversation_id || doc.id;
    const text = doc.response ?? doc.result ?? doc.text ?? doc.content ?? doc.output ?? trimmed;
    return { text: typeof text === "string" ? text : JSON.stringify(text, null, 2), conversationId: conv };
  } catch {
    // Try NDJSON stream-json fallback (last line with text/conversationId)
    let lastText = trimmed;
    let conv: string | undefined;
    for (const line of trimmed.split("\n")) {
      try {
        const obj = JSON.parse(line);
        if (obj.conversationId || obj.conversation_id) conv = obj.conversationId || obj.conversation_id;
        if (typeof obj.response === "string") lastText = obj.response;
        else if (typeof obj.result === "string") lastText = obj.result;
        else if (typeof obj.text === "string") lastText = obj.text;
      } catch {
        // ignore non-JSON lines
      }
    }
    return { text: lastText, conversationId: conv };
  }
}

export async function runAgy(opts: AgyRunOptions): Promise<AgyResult> {
  const cfg = loadBridgeConfig(opts.cwd);
  const bin = process.env.AGY_BIN || cfg.agy.binary || "agy";
  const model = opts.model || cfg.agy.defaultModel;
  const args = ["-p", opts.prompt, "--output-format", "json", "--mode", opts.mode];
  if (model) args.push("--model", model);
  if (opts.effort) args.push("--effort", opts.effort);
  if (opts.sandbox) args.push("--sandbox");
  if (opts.conversationId) args.push("--conversation", opts.conversationId);
  if (opts.jsonSchema) args.push("--json-schema", opts.jsonSchema);
  for (const dir of opts.addDirs ?? []) {
    if (dir) args.push("--add-dir", dir);
  }
  if (Array.isArray(cfg.agy.extraArgs) && cfg.agy.extraArgs.length > 0) {
    args.push(...cfg.agy.extraArgs);
  }

  const env = { ...process.env };
  if (opts.guardRole) {
    env.HIVEMILL_AGY_ROLE = opts.guardRole;
  }

  return new Promise((resolve, reject) => {
    const child = spawn(bin, args, { cwd: opts.cwd, env, stdio: ["ignore", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";

    const onAbort = () => {
      child.kill("SIGTERM");
      setTimeout(() => child.kill("SIGKILL"), 2000).unref();
    };
    if (opts.signal) {
      if (opts.signal.aborted) {
        onAbort();
      } else {
        opts.signal.addEventListener("abort", onAbort, { once: true });
      }
    }

    child.stdout.on("data", (chunk: Buffer) => {
      stdout += chunk.toString("utf8");
      if (opts.onUpdate) opts.onUpdate(`agy running (${stdout.length} bytes)...`);
    });
    child.stderr.on("data", (chunk: Buffer) => {
      stderr += chunk.toString("utf8");
    });

    child.on("error", (err) => reject(new Error(`failed to start ${bin}: ${err.message}`)));
    child.on("close", (code) => {
      if (opts.signal) opts.signal.removeEventListener("abort", onAbort);
      if (code !== 0) {
        reject(new Error(`agy exited ${code}: ${stderr.trim() || stdout.trim()}`));
        return;
      }
      const parsed = parseAgyOutput(stdout);
      resolve({ text: parsed.text, conversationId: parsed.conversationId, rawStdout: stdout });
    });
  });
}

function buildContextPrompt(prompt: string, cwd: string, files?: string[], includeDiff?: boolean, defaultContextFiles?: string[]): string {
  const parts: string[] = [];
  if (defaultContextFiles && defaultContextFiles.length > 0) {
    for (const rel of defaultContextFiles) {
      try {
        const abs = path.resolve(cwd, rel);
        if (!fs.existsSync(abs)) continue;
        const content = fs.readFileSync(abs, "utf8").trim();
        if (content) parts.push(`=== Context: ${rel} ===\n${content}`);
      } catch {
        // ignore unreadable context files
      }
    }
  }
  parts.push(prompt);
  if (files && files.length > 0) {
    parts.push("\n## Referenced Files");
    for (const rel of files) {
      const abs = path.resolve(cwd, rel);
      try {
        const content = fs.readFileSync(abs, "utf8");
        const clipped = content.length > 12000 ? content.slice(0, 12000) + "\n...(truncated)" : content;
        parts.push(`\n### ${rel}\n\`\`\`\n${clipped}\n\`\`\``);
      } catch (err: any) {
        parts.push(`\n### ${rel}\n(unreadable: ${err?.message || err})`);
      }
    }
  }
  if (includeDiff) {
    try {
      const diff = execFileSync("git", ["-C", cwd, "diff", "--stat"], { encoding: "utf8" });
      if (diff.trim()) {
        parts.push(`\n## Git Diff Stat\n\`\`\`\n${diff.trim()}\n\`\`\``);
      }
    } catch {
      // ignore if not a git repo
    }
  }
  return parts.join("\n");
}

export default function (pi: ExtensionAPI) {
  pi.registerTool({
    name: "agy_consult",
    label: "Antigravity Consult",
    description: "Consult Antigravity CLI (agy) in read-only sandboxed plan mode and pipe the response back to pi.",
    parameters: Type.Object({
      prompt: Type.String({ description: "Question, review, or analysis prompt for agy" }),
      model: Type.Optional(Type.String({ description: "agy model ID (default: gemini-4-carbon-high)" })),
      effort: Type.Optional(Type.String({ description: "Reasoning effort: low|medium|high|xhigh|max" })),
      files: Type.Optional(Type.Array(Type.String(), { description: "Relative file paths to include in context" })),
      includeDiff: Type.Optional(Type.Boolean({ description: "Include git diff --stat in context" })),
      addDirs: Type.Optional(Type.Array(Type.String(), { description: "Extra directories to pass via --add-dir" })),
      conversationId: Type.Optional(Type.String({ description: "Previous agy conversationId to continue" })),
      jsonSchema: Type.Optional(Type.String({ description: "Optional JSON schema string or file path" })),
    }),
    async execute(_id, params, signal, onUpdate, ctx) {
      const fullPrompt = buildContextPrompt(params.prompt, ctx.cwd, params.files, params.includeDiff);
      const res = await runAgy({
        prompt: fullPrompt,
        cwd: ctx.cwd,
        model: params.model || "gemini-4-carbon-high",
        effort: params.effort,
        mode: "plan",
        sandbox: true,
        addDirs: params.addDirs,
        conversationId: params.conversationId,
        jsonSchema: params.jsonSchema,
        guardRole: "reviewer",
        signal,
        onUpdate: (msg) => onUpdate?.({ content: [{ type: "text", text: msg }] }),
      });
      const header = res.conversationId ? `[agy conversationId=${res.conversationId}]\n` : "";
      return {
        content: [{ type: "text", text: header + res.text }],
        details: { conversationId: res.conversationId },
      };
    },
  });

  pi.registerTool({
    name: "agy_exec",
    label: "Antigravity Exec",
    description: "Delegate an edit/build task to Antigravity CLI (agy) in auto mode with .agents/hooks.json guard active.",
    parameters: Type.Object({
      prompt: Type.String({ description: "Task instructions for agy" }),
      model: Type.Optional(Type.String({ description: "agy model ID (default: gemini-4-carbon-high, or the router plan model)" })),
      effort: Type.Optional(Type.String({ description: "Reasoning effort: low|medium|high|xhigh|max" })),
      files: Type.Optional(Type.Array(Type.String(), { description: "Relative file paths to inline as execution evidence" })),
      includeDiff: Type.Optional(Type.Boolean({ description: "Include git diff --stat in the execution brief" })),
      addDirs: Type.Optional(Type.Array(Type.String(), { description: "Extra directories to pass via --add-dir" })),
      conversationId: Type.Optional(Type.String({ description: "Previous agy conversationId to continue (default: the router conversation)" })),
      guardRole: Type.Optional(Type.String({ description: "Hivemill guard role (default: coder)" })),
    }),
    async execute(_id, params, signal, onUpdate, ctx) {
      const role = params.guardRole || (process.env.FACTORY_ROLE === "task" ? "coder" : process.env.HIVEMILL_AGY_ROLE || "coder");
      const cfg = loadBridgeConfig(ctx.cwd);
      const brief = buildContextPrompt(params.prompt, ctx.cwd, params.files, params.includeDiff, cfg.defaultContextFiles);
      const plan = agySessionState.lastPlan;
      const fullPrompt = plan ? `## Approved agy plan (follow it)\n${plan}\n\n## Execution task\n${brief}` : brief;
      const res = await runAgy({
        prompt: fullPrompt,
        cwd: ctx.cwd,
        model: params.model || agySessionState.lastModel || "gemini-4-carbon-high",
        effort: params.effort,
        mode: "auto",
        sandbox: false,
        addDirs: params.addDirs,
        conversationId: params.conversationId || agySessionState.conversationId,
        guardRole: role,
        signal,
        onUpdate: (msg) => onUpdate?.({ content: [{ type: "text", text: msg }] }),
      });
      let status = "";
      try {
        status = execFileSync("git", ["-C", ctx.cwd, "status", "--short"], { encoding: "utf8" }).trim();
      } catch {
        // ignore
      }
      const header = res.conversationId ? `[agy conversationId=${res.conversationId}]\n` : "";
      const footer = status ? `\n\n[git status --short]\n${status}` : "";
      return {
        content: [{ type: "text", text: header + res.text + footer }],
        details: { conversationId: res.conversationId, gitStatus: status },
      };
    },
  });

  pi.registerCommand("agy", {
    description: "Consult agy from pi: /agy [--model M] <prompt>",
    handler: async (args, ctx) => {
      let rest = args.trim();
      let model = "gemini-4-carbon-high";
      if (rest.startsWith("--model ")) {
        const parts = rest.slice(8).trim().split(/\s+/);
        model = parts.shift() || model;
        rest = parts.join(" ");
      }
      if (!rest) {
        ctx.ui.notify("Usage: /agy [--model M] <prompt>", "warning");
        return;
      }
      const res = await runAgy({ prompt: rest, cwd: ctx.cwd, model, mode: "plan", sandbox: true, guardRole: "reviewer" });
      ctx.ui.notify(res.text.slice(0, 1000), "info");
    },
  });

  pi.registerCommand("agy-models", {
    description: "List available Antigravity CLI models",
    handler: async (_args, ctx) => {
      const out = execFileSync(process.env.AGY_BIN || "agy", ["models"], { encoding: "utf8" });
      ctx.ui.notify(out.trim(), "info");
    },
  });
}
