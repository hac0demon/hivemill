import * as fs from "node:fs";
import * as path from "node:path";

export interface AgyBridgeConfig {
  binary: string;
  defaultModel: string;
  timeoutSeconds: number;
  extraArgs: string[];
  complexModel: string;
  complexEffort: string;
  maxModel: string;
  maxEffort: string;
}

export interface RouterBridgeConfig {
  gateLocal: boolean;
  failOpen: boolean;
  maxFiles: number;
  maxFileChars: number;
  briefGit: boolean;
  timeoutSeconds: number;
}

export interface CodexBridgeConfig {
  binary: string;
  defaultModel: string;
  defaultEffort: string;
  profile: string;
  sandbox: string;
  execSandbox: string;
  enableHooks: boolean;
  bypassHookTrust: boolean;
  timeoutSeconds: number;
  extraArgs: string[];
}

export interface LocalRouterBridgeConfig {
  mode: string;
  localEndpoint: string;
  localModel: string;
  agyModel: string;
  codexModel: string;
  codexEffort: string;
}

export interface BridgeConfig {
  version: number;
  defaultContextFiles: string[];
  agy: AgyBridgeConfig;
  codex: CodexBridgeConfig;
  localRouter: LocalRouterBridgeConfig;
  router: RouterBridgeConfig;
}

const DEFAULT_CONFIG: BridgeConfig = {
  version: 1,
  defaultContextFiles: ["AGENTS.md"],
  agy: {
    binary: "agy",
    defaultModel: "gemini-2.5-flash",
    timeoutSeconds: 180,
    extraArgs: [],
    complexModel: "gemini-4-carbon",
    complexEffort: "medium",
    maxModel: "gemini-4-neon",
    maxEffort: "high",
  },
  codex: {
    binary: "codex",
    defaultModel: "gpt-5.4-mini",
    defaultEffort: "medium",
    profile: "",
    sandbox: "read-only",
    execSandbox: "workspace-write",
    enableHooks: true,
    bypassHookTrust: true,
    timeoutSeconds: 300,
    extraArgs: [],
  },
  localRouter: {
    mode: "local",
    localEndpoint: "http://127.0.0.1:11434/v1",
    localModel: "qwen2.5-coder:7b",
    agyModel: "gemini-2.5-flash",
    codexModel: "gpt-5.4-mini",
    codexEffort: "low",
  },
  router: {
    gateLocal: true,
    failOpen: true,
    maxFiles: 5,
    maxFileChars: 12000,
    briefGit: true,
    timeoutSeconds: 240,
  },
};

function readJsonIfExists(filePath: string): Record<string, unknown> | null {
  try {
    if (!fs.existsSync(filePath)) return null;
    const raw = fs.readFileSync(filePath, "utf8");
    const parsed = JSON.parse(raw);
    return parsed && typeof parsed === "object" ? (parsed as Record<string, unknown>) : null;
  } catch {
    return null;
  }
}

function mergeSection<T extends object>(base: T, ...overrides: Array<unknown>): T {
  const out = { ...base };
  for (const ov of overrides) {
    if (ov && typeof ov === "object" && !Array.isArray(ov)) {
      Object.assign(out, ov);
    }
  }
  return out;
}

export function loadBridgeConfig(cwd: string): BridgeConfig {
  const base = readJsonIfExists(path.join(cwd, ".pi", "cli-bridges.json")) ?? {};
  const local = readJsonIfExists(path.join(cwd, ".pi", "cli-bridges.local.json")) ?? {};

  const defaultContextFiles = Array.isArray(local.defaultContextFiles)
    ? (local.defaultContextFiles as string[])
    : Array.isArray(base.defaultContextFiles)
      ? (base.defaultContextFiles as string[])
      : DEFAULT_CONFIG.defaultContextFiles;

  return {
    version: typeof local.version === "number" ? local.version : typeof base.version === "number" ? base.version : 1,
    defaultContextFiles,
    agy: mergeSection(DEFAULT_CONFIG.agy, base.agy, local.agy),
    codex: mergeSection(DEFAULT_CONFIG.codex, base.codex, local.codex),
    localRouter: mergeSection(DEFAULT_CONFIG.localRouter, base.localRouter, local.localRouter),
    router: mergeSection(DEFAULT_CONFIG.router, base.router, local.router),
  };
}

export function buildContextPrompt(
  cwd: string,
  prompt: string,
  contextFiles?: string[],
  defaultContextFiles: string[] = ["AGENTS.md"],
): string {
  const files = contextFiles && contextFiles.length > 0 ? contextFiles : defaultContextFiles;
  const sections: string[] = [];

  for (const rel of files) {
    const abs = path.isAbsolute(rel) ? rel : path.resolve(cwd, rel);
    try {
      if (!fs.existsSync(abs)) continue;
      const content = fs.readFileSync(abs, "utf8").trim();
      if (content) {
        sections.push(`=== Context: ${rel} ===\n${content}`);
      }
    } catch {
      // Ignore unreadable context files
    }
  }

  if (sections.length === 0) {
    return prompt;
  }
  return `${sections.join("\n\n")}\n\n=== Task ===\n${prompt}`;
}
