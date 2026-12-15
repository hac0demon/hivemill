import type { ExtensionAPI } from "@mariozechner/pi-coding-agent";
import { Type } from "@sinclair/typebox";
import * as fs from "node:fs";
import * as path from "node:path";
import { loadBridgeConfig } from "./bridge-config";

export type RouteTier = "local" | "standard" | "agy-heavy";

const SENSITIVE_PREFIXES = [
  "go/internal/guard/",
  "roles/hooks/",
  "roles/hivemill/",
  ".github/workflows/",
  "systemd/",
];

export function classifyTaskComplexity(prompt: string, files: string[] = []): { tier: RouteTier; reason: string } {
  for (const f of files) {
    const norm = f.replace(/^\.\//, "");
    if (SENSITIVE_PREFIXES.some((p) => norm.startsWith(p))) {
      return { tier: "agy-heavy", reason: `touches sensitive path ${norm}` };
    }
  }
  const lower = prompt.toLowerCase();
  if (lower.includes("security") || lower.includes("architecture") || lower.includes("refactor") || files.length > 4) {
    return { tier: "agy-heavy", reason: "multi-file or architectural/security scope" };
  }
  if (files.length <= 2 && (lower.includes("summarize") || lower.includes("locate") || lower.includes("find") || lower.includes("boilerplate"))) {
    return { tier: "local", reason: "small read-only or mechanical subtask" };
  }
  return { tier: "standard", reason: "default task complexity" };
}

export default function (pi: ExtensionAPI) {
  let mode: "auto" | "local" | "cloud" | "agy" | "codex" = "auto";

  pi.on("session_start", async (_event, ctx) => {
    ctx.ui.setStatus("local-router", `route:${mode}`);
  });

  pi.registerTool({
    name: "local_subtask",
    label: "Local Subtask",
    description: "Run a simple read-only, summarization, or boilerplate subtask against a local OpenAI-compatible model endpoint.",
    parameters: Type.Object({
      prompt: Type.String({ description: "Focused prompt for the local model" }),
      files: Type.Optional(Type.Array(Type.String(), { description: "Optional relative file paths to inline (max 2 recommended)" })),
      model: Type.Optional(Type.String({ description: "Local model name override" })),
    }),
    async execute(_id, params, _signal, _onUpdate, ctx) {
      const cfg = loadBridgeConfig(ctx.cwd);
      const baseURL = (process.env.HIVEMILL_LOCAL_BASE_URL || cfg.localRouter.localEndpoint || "http://127.0.0.1:8080/v1").replace(/\/+$/, "");
      const model = params.model || process.env.HIVEMILL_LOCAL_MODEL || cfg.localRouter.localModel || "local-coder";
      const apiKey = process.env.HIVEMILL_LOCAL_API_KEY || "local";

      const parts = [params.prompt];
      for (const rel of params.files ?? []) {
        try {
          const text = fs.readFileSync(path.resolve(ctx.cwd, rel), "utf8");
          parts.push(`\n### ${rel}\n\`\`\`\n${text.slice(0, 8000)}\n\`\`\``);
        } catch (err: any) {
          parts.push(`\n### ${rel}\n(unreadable: ${err?.message || err})`);
        }
      }

      try {
        const res = await fetch(`${baseURL}/chat/completions`, {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            Authorization: `Bearer ${apiKey}`,
          },
          body: JSON.stringify({
            model,
            messages: [{ role: "user", content: parts.join("\n") }],
            temperature: 0.2,
          }),
        });
        if (!res.ok) {
          return {
            content: [{ type: "text", text: `[local_subtask escalated] HTTP ${res.status} from ${baseURL}; handle in active model or agy_consult.` }],
            details: { escalated: true, status: res.status },
          };
        }
        const data: any = await res.json();
        const text = data?.choices?.[0]?.message?.content || "";
        return {
          content: [{ type: "text", text: text || "(empty response from local model)" }],
          details: { escalated: false, model },
        };
      } catch (err: any) {
        return {
          content: [{ type: "text", text: `[local_subtask escalated] ${err?.message || err}; handle in active model or agy_consult.` }],
          details: { escalated: true, error: String(err) },
        };
      }
    },
  });

  pi.registerCommand("route", {
    description: "Set or inspect local/cloud/agy/codex routing mode: /route [auto|local|cloud|agy|codex|status]",
    handler: async (args, ctx) => {
      const arg = args.trim().toLowerCase();
      if (arg === "auto" || arg === "local" || arg === "cloud" || arg === "agy" || arg === "codex") {
        mode = arg;
        ctx.ui.setStatus("local-router", `route:${mode}`);
        ctx.ui.notify(`Routing mode set to ${mode}`, "info");
        return;
      }
      ctx.ui.notify(`Current routing mode: ${mode}`, "info");
    },
  });
}
