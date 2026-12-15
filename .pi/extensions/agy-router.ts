import type { ExtensionAPI } from "@mariozechner/pi-coding-agent";
import { execFileSync } from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import { buildContextPrompt, loadBridgeConfig, type BridgeConfig } from "./bridge-config";
import { agySessionState, runAgy } from "./agy";
import { classifyTaskComplexity, type RouteTier } from "./local-router";

const AGY_DIRECTIVE = [
  "ROUTING DIRECTIVE (agy-router): this task was classified agy-heavy.",
  "Follow the agy plan in the conversation (injected immediately, or delivered as a follow-up message); do not re-derive architecture, security or refactor decisions with the local model.",
  "Use agy_consult for further read-only analysis and agy_exec for edits/builds; local_subtask is blocked for this turn.",
].join(" ");

const PATH_RE = /(?:^|[\s"\'`(=,])((?:[\w@.-]+\/)*[\w@.-]+\.(?:ts|tsx|js|mjs|cjs|jsx|json|md|go|py|rs|java|kt|sh|bash|zsh|yaml|yml|toml|css|html|sql|proto))/g;

function extractPaths(prompt: string, cwd: string, limit: number): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  const root = path.resolve(cwd);
  for (const m of prompt.matchAll(PATH_RE)) {
    const rel = m[1].replace(/^\.\//, "");
    if (seen.has(rel)) continue;
    const abs = path.resolve(cwd, rel);
    if (!abs.startsWith(root)) continue;
    try {
      if (!fs.statSync(abs).isFile()) continue;
    } catch {
      continue;
    }
    seen.add(rel);
    out.push(rel);
    if (out.length >= limit) break;
  }
  return out;
}

function gitSection(cwd: string): string[] {
  const run = (args: string[]) => {
    try {
      return execFileSync("git", ["-C", cwd, ...args], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim();
    } catch {
      return "";
    }
  };
  const parts: string[] = [];
  const branch = run(["branch", "--show-current"]);
  const status = run(["status", "--short"]);
  const diff = run(["diff", "--stat"]);
  const log = run(["log", "-5", "--oneline"]);
  if (branch) parts.push(`Branch: ${branch}`);
  if (status) parts.push("\n## Git Status\n```\n" + status.slice(0, 4000) + "\n```");
  if (diff) parts.push("\n## Git Diff Stat\n```\n" + diff.slice(0, 4000) + "\n```");
  if (log) parts.push("\n## Recent Commits\n```\n" + log.slice(0, 2000) + "\n```");
  return parts;
}

function buildBrief(prompt: string, cwd: string, files: string[], cfg: BridgeConfig, tier: RouteTier, reason: string): string {
  const parts = [buildContextPrompt(cwd, prompt, undefined, cfg.defaultContextFiles)];
  parts.push(`\n## Routing\nTier: ${tier} (${reason}). This is the hardest task class: produce a concrete plan with file-level steps, risks and verification.`);
  if (cfg.router.briefGit) parts.push(...gitSection(cwd));
  if (files.length > 0) {
    parts.push("\n## Referenced Files");
    for (const rel of files) {
      try {
        const text = fs.readFileSync(path.resolve(cwd, rel), "utf8");
        const clipped = text.length > cfg.router.maxFileChars ? text.slice(0, cfg.router.maxFileChars) + "\n...(truncated)" : text;
        parts.push(`\n### ${rel}\n\`\`\`\n${clipped}\n\`\`\``);
      } catch (err: any) {
        parts.push(`\n### ${rel}\n(unreadable: ${err?.message || err})`);
      }
    }
  }
  return parts.join("\n");
}

export default function agyRouter(pi: ExtensionAPI) {
  let tier: RouteTier = "standard";
  let gateActive = false;
  let conversationId: string | undefined;
  let lastPlan: { hash: string; text: string; model: string } | null = null;
  let inflightHash: string | null = null;

  pi.on("session_start", async (_event, ctx) => {
    ctx.ui.setStatus("agy-router", "tier:standard");
  });

  pi.on("before_agent_start", async (event, ctx) => {
    if (event.reason !== "prompt" || !event.prompt.trim()) return;
    const cfg = loadBridgeConfig(ctx.cwd);
    const prompt = event.prompt;
    const files = extractPaths(prompt, ctx.cwd, cfg.router.maxFiles);
    const cls = classifyTaskComplexity(prompt, files);
    tier = cls.tier;
    gateActive = false;
    ctx.ui.setStatus("agy-router", `tier:${tier}`);
    if (tier !== "agy-heavy") return;

    const lower = prompt.toLowerCase();
    const useMax = /security|architecture|refactor|guard|hook|migration/.test(lower);
    const family = useMax ? cfg.agy.maxModel : cfg.agy.complexModel;
    const effort = useMax ? cfg.agy.maxEffort : cfg.agy.complexEffort;
    const model = /-(?:low|medium|high|xhigh|max)$/.test(family) ? family : effort ? `${family}-${effort}` : family;
    const hash = `${model}:${prompt.length}:${prompt.slice(0, 200)}`;
    gateActive = true;
    if (lastPlan && lastPlan.hash === hash && lastPlan.model === model) {
      ctx.ui.notify(`agy-router: agy plan reused (${model})`, "info");
      return {
        message: { customType: "agy-plan", content: `[agy plan via ${model}]\n${lastPlan.text}`, display: true },
        systemPrompt: [...event.systemPrompt, AGY_DIRECTIVE],
      };
    }
    if (inflightHash !== hash) {
      inflightHash = hash;
      const brief = buildBrief(prompt, ctx.cwd, files, cfg, tier, cls.reason);
      ctx.ui.setStatus("agy-router", `tier:${tier} agy:planning`);
      ctx.ui.notify(`agy-router: agy planning (${model})`, "info");
      runAgy({ prompt: brief, cwd: ctx.cwd, model, mode: "plan", sandbox: true, guardRole: "reviewer", conversationId })
        .then((res) => {
          if (res.conversationId) conversationId = res.conversationId;
          const planText = res.text?.trim() || "(agy returned an empty plan)";
          lastPlan = { hash, text: planText, model };
          agySessionState.lastPlan = planText;
          agySessionState.lastModel = model;
          agySessionState.conversationId = conversationId;
          if (inflightHash === hash) inflightHash = null;
          pi.sendMessage({ customType: "agy-plan", content: `[agy plan via ${model}]\n${planText}`, display: true }, { triggerTurn: true });
          ctx.ui.notify(`agy-router: agy plan ready (${model})`, "info");
        })
        .catch((err: any) => {
          const msg = err?.message || String(err);
          if (inflightHash === hash) inflightHash = null;
          if (cfg.router.failOpen) {
            gateActive = false;
            ctx.ui.notify(`agy-router: agy failed (${msg}); continuing locally`, "warning");
          } else {
            ctx.ui.notify(`agy-router: agy failed (${msg}); local path stays blocked`, "error");
          }
        });
    }
    return { systemPrompt: [...event.systemPrompt, AGY_DIRECTIVE] };
  });

  pi.on("tool_call", async (event, ctx) => {
    if (event.toolName !== "local_subtask") return;
    if (tier !== "agy-heavy" || !gateActive) return;
    return {
      block: true,
      reason: "agy-router: agy-heavy task (agy is planning it). Use agy_consult or agy_exec (gemini-4-carbon-high / gemini-4-neon-xhigh) instead of local_subtask.",
    };
  });

  pi.registerCommand("agy-route", {
    description: "Inspect agy-router state: /agy-route [status]",
    handler: async (_args, ctx) => {
      ctx.ui.notify(`agy-router tier=${tier} gate=${gateActive} conversation=${conversationId ?? "none"}${lastPlan ? ` plan=${lastPlan.model}` : ""}`, "info");
    },
  });
}
