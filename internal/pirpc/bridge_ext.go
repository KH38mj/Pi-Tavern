package pirpc

import (
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

const bridgeExtensionTemplate = `import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

interface ParamCompatNote {
	api: string;
	param: string;
	action: "mapped" | "omitted" | "clamped";
	target?: string;
	reason: string;
}

interface BridgeTurnContext {
	budgetTurn?: number;
	defaultReplyLimit?: number;
	singleBatchInput?: number;
	active: boolean;
	systemPrompt: string;
	historyMessages: any[];
	tailContext: string;
	hasCardLore: boolean;
	hasMVU: boolean;
	hasRecall: boolean;
	hasPresetTools: boolean;
	strictView?: boolean;
	viewId?: string;
	strictAllowedTools?: string[];
	disabledTools?: string[];
	promptCacheKey?: string;
	turnAPI?: string;
	modelMaxTokens?: number;
	modelCompat?: Record<string, unknown>;
	providerParams?: {
		reasoningEffort?: string;
		thinkingConfig?: Record<string, unknown>;
		temperature?: number;
		top_p?: number;
		top_k?: number;
		frequency_penalty?: number;
		presence_penalty?: number;
		max_tokens?: number;
		stop?: string[];
		seed?: number;
	};
}

const TAVERN_TOOL_SPECS: any[] = __TAVERN_TOOL_SPECS_JSON__;
const TAVERN_STRICT_TOOL_SPECS: any[] = __TAVERN_STRICT_TOOL_SPECS_JSON__;
const TAVERN_STRICT_SPEC_MAP = new Map<string, any>(
	TAVERN_STRICT_TOOL_SPECS.map((s: any) => [String(s?.name ?? ""), s]),
);

const BRIDGE_URL = process.env.PI_TAVERN_BRIDGE_URL || "";
const BRIDGE_TOKEN = process.env.PI_TAVERN_BRIDGE_TOKEN || "";

async function callBridge<T = any>(path: string, body?: unknown): Promise<T> {
	if (!BRIDGE_URL) {
		throw new Error("PI_TAVERN_BRIDGE_URL not configured");
	}
	const res = await fetch(BRIDGE_URL + path, {
		method: body !== undefined ? "POST" : "GET",
		headers: {
			"Content-Type": "application/json",
			"Authorization": "Bearer " + BRIDGE_TOKEN,
		},
		body: body !== undefined ? JSON.stringify(body) : undefined,
	});
	if (!res.ok) {
		const txt = await res.text();
		throw new Error("Pi-Tavern bridge HTTP " + res.status + ": " + txt);
	}
	return (await res.json()) as T;
}

export default function tavernRpcBridge(pi: ExtensionAPI) {
	let cachedTurnCtx: BridgeTurnContext | null = null;
	let turnContextFailed = false;
	const approvedSkillIds = new Map<string, string>();

	function escapeSkillXml(value: string): string {
		return String(value ?? "")
			.replace(/&/g, "&amp;")
			.replace(/</g, "&lt;")
			.replace(/>/g, "&gt;")
			.replace(/"/g, "&quot;")
			.replace(/'/g, "&apos;");
	}

	function formatSkillCatalog(skills: any[]): string {
		if (!Array.isArray(skills) || skills.length === 0) return "";
		const lines = [
			"The following skills provide specialized instructions for specific tasks.",
			"Use the skill_read tool with the skill name or id to load a skill's full instructions when the task matches its description.",
			"",
			"<available_skills>",
		];
		for (const skill of skills) {
			const name = String(skill?.name ?? "").trim();
			if (!name) continue;
			const id = "skill:" + name;
			lines.push("  <skill>");
			lines.push("	<name>" + escapeSkillXml(name) + "</name>");
			lines.push("	<id>" + escapeSkillXml(id) + "</id>");
			lines.push("	<description>" + escapeSkillXml(skill.description) + "</description>");
			lines.push("  </skill>");
		}
		lines.push("</available_skills>");
		return lines.join("\n");
	}

	function disabledToolSet(ctx: BridgeTurnContext | null): Set<string> {
		const out = new Set<string>();
		if (Array.isArray(ctx?.disabledTools)) {
			for (const name of ctx.disabledTools) {
				if (typeof name === "string" && name.length > 0) {
					out.add(name);
				}
			}
		}
		return out;
	}

	type ClassifiedTool =
		| { kind: "openai_chat"; name: string }
		| { kind: "openai_responses"; name: string }
		| { kind: "anthropic"; name: string }
		| { kind: "gemini_decls" }
		| { kind: "unknown" };

	function classifyToolItem(item: any): ClassifiedTool {
		if (!item || typeof item !== "object" || Array.isArray(item)) return { kind: "unknown" };
		if (item.type === "function" && item.function && typeof item.function === "object" && typeof item.function.name === "string" && item.function.name.length > 0) {
			return { kind: "openai_chat", name: item.function.name };
		}
		if (item.type === "function" && typeof item.name === "string" && item.name.length > 0) {
			return { kind: "openai_responses", name: item.name };
		}
		if (typeof item.name === "string" && item.name.length > 0 && item.input_schema && typeof item.input_schema === "object" && !Array.isArray(item.input_schema) && (!item.type || item.type === "custom")) {
			return { kind: "anthropic", name: item.name };
		}
		if (Array.isArray(item.functionDeclarations)) {
			for (const d of item.functionDeclarations) {
				if (!d || typeof d !== "object" || typeof d.name !== "string" || d.name.length === 0) {
					return { kind: "unknown" };
				}
			}
			return { kind: "gemini_decls" };
		}
		return { kind: "unknown" };
	}

	function hasRecognizedRequestShape(payload: any): boolean {
		if (!payload || typeof payload !== "object" || Array.isArray(payload)) return false;
		return (
			Array.isArray(payload.messages) ||
			Array.isArray(payload.input) ||
			typeof payload.input === "string" ||
			Array.isArray(payload.contents)
		);
	}

	function hasUnrecognizedToolContainers(payload: any): boolean {
		if (!payload || typeof payload !== "object") return true;
		for (const target of [payload, payload.config, payload.generationConfig]) {
			if (!target || typeof target !== "object") continue;
			if (target.functions !== undefined || target.tool_definitions !== undefined || target.toolDefinitions !== undefined) {
				return true;
			}
			if (target.tools !== undefined && !Array.isArray(target.tools)) {
				return true;
			}
			if (target.functionDeclarations !== undefined && !Array.isArray(target.functionDeclarations)) {
				return true;
			}
		}
		for (const nestedKey of ["request", "body", "params"]) {
			const nested = payload[nestedKey];
			if (nested && typeof nested === "object") {
				if (
					nested.tools !== undefined ||
					nested.functions !== undefined ||
					nested.functionDeclarations !== undefined ||
					nested.toolConfig !== undefined ||
					nested.tool_definitions !== undefined
				) {
					return true;
				}
			}
		}
		return false;
	}

	function validateKnownToolShapesOnTarget(target: any): boolean {
		if (!target || typeof target !== "object") return true;
		if (target.tools !== undefined) {
			if (!Array.isArray(target.tools)) return false;
			for (const item of target.tools) {
				if (classifyToolItem(item).kind === "unknown") return false;
			}
		}
		if (target.functionDeclarations !== undefined) {
			if (!Array.isArray(target.functionDeclarations)) return false;
			for (const decl of target.functionDeclarations) {
				if (!decl || typeof decl !== "object" || typeof decl.name !== "string" || decl.name.length === 0) {
					return false;
				}
			}
		}
		return true;
	}

	function stripDisabledToolsOnTarget(target: any, disabledSet: Set<string>): boolean {
		if (!target || typeof target !== "object" || disabledSet.size === 0) return true;
		if (target.tools !== undefined) {
			if (!Array.isArray(target.tools)) return false;
			const kept: any[] = [];
			const seenNames = new Set<string>();
			for (const item of target.tools) {
				const cls = classifyToolItem(item);
				if (cls.kind === "unknown") return false;
				if (cls.kind === "openai_chat" || cls.kind === "openai_responses" || cls.kind === "anthropic") {
					if (disabledSet.has(cls.name) || seenNames.has(cls.name)) continue;
					seenNames.add(cls.name);
					kept.push(item);
				} else if (cls.kind === "gemini_decls") {
					const decls: any[] = [];
					for (const d of item.functionDeclarations) {
						if (disabledSet.has(d.name) || seenNames.has(d.name)) continue;
						seenNames.add(d.name);
						decls.push(d);
					}
					if (decls.length > 0) {
						kept.push({ ...item, functionDeclarations: decls });
					}
				}
			}
			if (kept.length > 0) {
				target.tools = kept;
			} else {
				delete target.tools;
			}
		}
		if (target.functionDeclarations !== undefined) {
			if (!Array.isArray(target.functionDeclarations)) return false;
			const seenNames = new Set<string>();
			const decls: any[] = [];
			for (const d of target.functionDeclarations) {
				if (!d || typeof d !== "object" || typeof d.name !== "string" || d.name.length === 0) return false;
				if (disabledSet.has(d.name) || seenNames.has(d.name)) continue;
				seenNames.add(d.name);
				decls.push(d);
			}
			if (decls.length > 0) {
				target.functionDeclarations = decls;
			} else {
				delete target.functionDeclarations;
			}
		}
		if (target.toolConfig && typeof target.toolConfig === "object") {
			const fc = target.toolConfig.functionCallingConfig;
			if (fc && Array.isArray(fc.allowedFunctionNames)) {
				fc.allowedFunctionNames = fc.allowedFunctionNames.filter((n: any) => typeof n === "string" && !disabledSet.has(n));
			}
			if (!target.tools && !target.functionDeclarations) {
				delete target.toolConfig;
			}
		}
		return true;
	}

	function strictAllowedSet(ctx: BridgeTurnContext | null): Set<string> {
		const out = new Set<string>();
		if (Array.isArray(ctx?.strictAllowedTools)) {
			for (const name of ctx.strictAllowedTools) {
				if (typeof name === "string" && name.length > 0 && TAVERN_STRICT_SPEC_MAP.has(name)) {
					out.add(name);
				}
			}
		}
		return out;
	}

	function filterStrictToolsOnTarget(target: any, allowedSet: Set<string>): boolean {
		if (!target || typeof target !== "object") return true;
		if (target.tools !== undefined) {
			if (!Array.isArray(target.tools)) return false;
			const kept: any[] = [];
			const seenNames = new Set<string>();
			for (const item of target.tools) {
				const cls = classifyToolItem(item);
				if (cls.kind === "unknown") return false;
				if (cls.kind === "openai_chat") {
					if (!allowedSet.has(cls.name) || seenNames.has(cls.name)) continue;
					seenNames.add(cls.name);
					const spec = TAVERN_STRICT_SPEC_MAP.get(cls.name);
					if (spec) {
						item.function = {
							...item.function,
							description: spec.description,
							parameters: spec.parameters,
						};
					}
					kept.push(item);
				} else if (cls.kind === "openai_responses") {
					if (!allowedSet.has(cls.name) || seenNames.has(cls.name)) continue;
					seenNames.add(cls.name);
					const spec = TAVERN_STRICT_SPEC_MAP.get(cls.name);
					if (spec) {
						item.description = spec.description;
						item.parameters = spec.parameters;
					}
					kept.push(item);
				} else if (cls.kind === "anthropic") {
					if (!allowedSet.has(cls.name) || seenNames.has(cls.name)) continue;
					seenNames.add(cls.name);
					const spec = TAVERN_STRICT_SPEC_MAP.get(cls.name);
					if (spec) {
						item.description = spec.description;
						item.input_schema = spec.parameters;
					}
					kept.push(item);
				} else if (cls.kind === "gemini_decls") {
					const decls: any[] = [];
					for (const decl of item.functionDeclarations) {
						if (!allowedSet.has(decl.name) || seenNames.has(decl.name)) continue;
						seenNames.add(decl.name);
						const spec = TAVERN_STRICT_SPEC_MAP.get(decl.name);
						decls.push(spec ? { ...decl, description: spec.description, parameters: spec.parameters } : decl);
					}
					if (decls.length > 0) {
						kept.push({ ...item, functionDeclarations: decls });
					}
				}
			}
			if (kept.length > 0) {
				target.tools = kept;
			} else {
				delete target.tools;
			}
		}
		if (target.functionDeclarations !== undefined) {
			if (!Array.isArray(target.functionDeclarations)) return false;
			const decls: any[] = [];
			const seenNames = new Set<string>();
			for (const decl of target.functionDeclarations) {
				if (!decl || typeof decl !== "object" || typeof decl.name !== "string" || decl.name.length === 0) return false;
				if (!allowedSet.has(decl.name) || seenNames.has(decl.name)) continue;
				seenNames.add(decl.name);
				const spec = TAVERN_STRICT_SPEC_MAP.get(decl.name);
				decls.push(spec ? { ...decl, description: spec.description, parameters: spec.parameters } : decl);
			}
			if (decls.length > 0) {
				target.functionDeclarations = decls;
			} else {
				delete target.functionDeclarations;
			}
		}
		if (target.toolConfig && typeof target.toolConfig === "object") {
			const fc = target.toolConfig.functionCallingConfig;
			if (fc && Array.isArray(fc.allowedFunctionNames)) {
				fc.allowedFunctionNames = fc.allowedFunctionNames.filter((n: any) => typeof n === "string" && allowedSet.has(n));
			}
			if (!target.tools && !target.functionDeclarations) {
				delete target.toolConfig;
			}
		}
		// Verify no disallowed or unknown tools remain on target.
		if (Array.isArray(target.tools)) {
			for (const item of target.tools) {
				const cls = classifyToolItem(item);
				if (cls.kind === "openai_chat" || cls.kind === "openai_responses" || cls.kind === "anthropic") {
					if (!allowedSet.has(cls.name)) return false;
				} else if (cls.kind === "gemini_decls") {
					for (const decl of item.functionDeclarations) {
						if (!allowedSet.has(decl?.name)) return false;
					}
				} else {
					return false;
				}
			}
		}
		if (Array.isArray(target.functionDeclarations)) {
			for (const decl of target.functionDeclarations) {
				if (!allowedSet.has(decl?.name)) return false;
			}
		}
		return true;
	}

	// Host-brokered on-demand reader for skills explicitly approved by Go host.
	// The model only selects a skill name/id; Go verifies active grants,
	// normalizes paths, checks symlinks/junctions, and enforces size caps.
	pi.registerTool({
		name: "skill_read",
		label: "Read Skill",
		description: "Load the full instructions of an approved skill by name or id when its catalog description matches the current task.",
		parameters: {
			type: "object",
			properties: {
				name: { type: "string", description: "Exact skill name or opaque id from the available skills list." },
				path: { type: "string", description: "Optional relative reference file path inside the approved skill directory (defaults to SKILL.md)." },
			},
			required: ["name"],
		},
		async execute(_id: string, params: any) {
			const name = String(params?.name ?? "").trim();
			const relPath = typeof params?.path === "string" ? params.path : "";
			if (!name) {
				return { content: [{ type: "text", text: "Skill name is required" }], details: { error: true }, isError: true };
			}
			try {
				const out = await callBridge<{ result: string; isError?: boolean }>("/tool/skill_read", {
					callId: String(_id || ""),
					name,
					id: approvedSkillIds.get(name) || name,
					path: relPath,
				});
				return {
					content: [{ type: "text", text: String(out.result ?? "") }],
					details: { skill: name },
					...(out.isError ? { isError: true } : {}),
				};
			} catch (err: any) {
				return { content: [{ type: "text", text: "Failed to read skill " + name + ": " + String(err?.message ?? err) }], details: { error: true }, isError: true };
			}
		},
	});

	// 1. Override system prompt cleanly for the active character card / scratchpad,
	// while preserving Pi's auto-loaded Skill catalog without preloading bodies.
	pi.on("before_agent_start", async (event: any) => {
		turnContextFailed = false;
		cachedTurnCtx = null;
		approvedSkillIds.clear();
		try {
			const ctx = await callBridge<BridgeTurnContext>("/turn-context");
			cachedTurnCtx = ctx;
			if (!ctx || !ctx.active) {
				turnContextFailed = true;
				return undefined;
			}
			if (ctx.strictView === true) {
				approvedSkillIds.clear();
				pi.setActiveTools(Array.from(strictAllowedSet(ctx)));
				return { systemPrompt: typeof ctx.systemPrompt === "string" ? ctx.systemPrompt : "" };
			}
			const singleBatch = (ctx.singleBatchInput ?? 0) > 0;
			const skills = Array.isArray(event?.systemPromptOptions?.skills)
				? event.systemPromptOptions.skills.filter((s: any) => s && !s.disableModelInvocation)
				: [];
			approvedSkillIds.clear();
			for (const skill of skills) {
				const sName = String(skill?.name ?? "").trim();
				if (sName) approvedSkillIds.set(sName, "skill:" + sName);
			}
			const currentTools = pi.getActiveTools();
			const active = new Set<string>(currentTools);
			if (ctx.hasPresetTools) {
				active.add("preset_tool");
			} else {
				active.delete("preset_tool");
			}
			if (skills.length > 0) {
				active.add("skill_read");
			} else {
				active.delete("skill_read");
			}
			for (const disabledName of disabledToolSet(ctx)) {
				active.delete(disabledName);
			}
			// Single-batch catch-up turns must never open any tool.
			const desired = singleBatch ? [] : Array.from(active);
			const changed = desired.length !== currentTools.length || desired.some((name) => !currentTools.includes(name));
			if (changed) {
				pi.setActiveTools(desired);
			}
			if (typeof ctx.systemPrompt === "string") {
				const catalog = singleBatch ? "" : formatSkillCatalog(skills);
				return { systemPrompt: catalog ? ctx.systemPrompt + "\n\n" + catalog : ctx.systemPrompt };
			}
		} catch (_err) {
			cachedTurnCtx = null;
			approvedSkillIds.clear();
			turnContextFailed = true;
		}
		return undefined;
	});

	// 1a. Re-check the turn's approved resource snapshot before Pi executes ANY
	// tool (native MCP, skills, host tools, proxy tools). Checks fail closed and
	// revocation is sticky for this turn. Tool results stay path-free.
	pi.on("tool_call", async (event: any) => {
		const disabledSet = disabledToolSet(cachedTurnCtx);
		if (disabledSet.size > 0) {
			const toolName = String(event?.toolName ?? "");
			if (disabledSet.has(toolName)) {
				return { block: true, reason: "实验控制已禁用工具: " + toolName, terminate: true };
			}
		}
		if (cachedTurnCtx?.strictView === true) {
			const allowedSet = strictAllowedSet(cachedTurnCtx);
			const toolName = String(event?.toolName ?? "");
			if (allowedSet.size === 0) {
				return { block: true, reason: "严格视角模式禁用所有工具", terminate: true };
			}
			if (!allowedSet.has(toolName)) {
				return { block: true, reason: "严格视角仅允许白名单只读检索工具: " + toolName, terminate: true };
			}
		}
		if (turnContextFailed) {
			return { block: true, reason: "回合上下文不可用，工具调用已拒绝", terminate: true };
		}
		if (cachedTurnCtx?.active && (cachedTurnCtx.singleBatchInput ?? 0) > 0) {
			return { block: true, reason: "单批请求不允许工具调用", terminate: true };
		}
		let decision: { allowed?: boolean; reason?: string } | null = null;
		try {
			decision = await callBridge<{ allowed?: boolean; reason?: string }>("/tool/approval", {
				toolName: String(event?.toolName ?? ""),
				toolCallId: String(event?.toolCallId ?? ""),
				viewId: typeof cachedTurnCtx?.viewId === "string" ? cachedTurnCtx.viewId : "",
				input: event?.input,
			});
		} catch (_err) {
			return { block: true, reason: "运行时资源批准检查失败，工具调用已拒绝", terminate: true };
		}
		if (!decision || decision.allowed !== true) {
			const reason = decision && typeof decision.reason === "string" && decision.reason.length > 0
				? decision.reason
				: "运行时资源批准已撤销，工具调用已拒绝";
			return { block: true, reason, terminate: true };
		}
		return undefined;
	});

	// 1b. Apply the active preset/settings sampling controls to the real provider
	// request (including tool-continuation rounds). Values are resolved per turn
	// from the tavern turn context, never cached across turns or written to Pi config.
	pi.on("before_provider_request", async (event: any, extensionCtx: any) => {
		const payload = event?.payload;
		if (turnContextFailed) {
			extensionCtx.abort();
			return payload;
		}
		if (!payload || typeof payload !== "object") {
			extensionCtx.abort();
			return payload;
		}
		const ctx = cachedTurnCtx ?? (await callBridge<BridgeTurnContext>("/turn-context").catch(() => null));
		if (!ctx?.active) {
			extensionCtx.abort();
			return payload;
		}
		const singleBatch = (ctx.singleBatchInput ?? 0) > 0;
		// Fail closed whenever the outbound request structure or tool container
		// shape is unrecognized and permission filtering cannot be confirmed.
		if (!hasRecognizedRequestShape(payload) || hasUnrecognizedToolContainers(payload)) {
			extensionCtx.abort();
			return payload;
		}
		if (ctx.strictView === true) {
			const viewId = typeof ctx.viewId === "string" ? ctx.viewId.trim() : "";
			if (!viewId) {
				extensionCtx.abort();
				return payload;
			}
			try {
				const verifyRes = await callBridge<{ allow?: boolean }>("/strict-verify", { viewId });
				if (!verifyRes || verifyRes.allow !== true) {
					extensionCtx.abort();
					return payload;
				}
			} catch (_err) {
				extensionCtx.abort();
				return payload;
			}
			const allowedSet = strictAllowedSet(ctx);
			try {
				if (allowedSet.size === 0) {
					for (const target of [payload, payload.config, payload.generationConfig]) {
						if (target && typeof target === "object") {
							delete target.tools;
							delete target.toolConfig;
							delete target.functionDeclarations;
							delete target.tool_choice;
							delete target.toolChoice;
						}
					}
					const hasTools = payload.tools !== undefined || payload.toolConfig !== undefined || payload.functionDeclarations !== undefined ||
						payload.config?.tools !== undefined || payload.config?.toolConfig !== undefined || payload.config?.functionDeclarations !== undefined ||
						payload.generationConfig?.tools !== undefined || payload.generationConfig?.toolConfig !== undefined || payload.generationConfig?.functionDeclarations !== undefined;
					if (hasTools) {
						extensionCtx.abort();
						return payload;
					}
				} else {
					for (const target of [payload, payload.config, payload.generationConfig]) {
						if (!filterStrictToolsOnTarget(target, allowedSet)) {
							extensionCtx.abort();
							return payload;
						}
					}
				}
			} catch (_err) {
				extensionCtx.abort();
				return payload;
			}
		} else if (singleBatch) {
			try {
				for (const target of [payload, payload.config, payload.generationConfig]) {
					if (target && typeof target === "object") {
						delete target.tools;
						delete target.toolConfig;
						delete target.functionDeclarations;
						delete target.tool_choice;
						delete target.toolChoice;
					}
				}
				const hasTools = payload.tools !== undefined || payload.toolConfig !== undefined || payload.functionDeclarations !== undefined ||
					payload.config?.tools !== undefined || payload.config?.toolConfig !== undefined || payload.config?.functionDeclarations !== undefined ||
					payload.generationConfig?.tools !== undefined || payload.generationConfig?.toolConfig !== undefined || payload.generationConfig?.functionDeclarations !== undefined;
				if (hasTools) {
					extensionCtx.abort();
					return payload;
				}
			} catch (_err) {
				extensionCtx.abort();
				return payload;
			}
		} else {
			const disabledSet = disabledToolSet(ctx);
			try {
				for (const target of [payload, payload.config, payload.generationConfig]) {
					if (!validateKnownToolShapesOnTarget(target)) {
						extensionCtx.abort();
						return payload;
					}
					if (disabledSet.size > 0 && !stripDisabledToolsOnTarget(target, disabledSet)) {
						extensionCtx.abort();
						return payload;
					}
				}
			} catch (_err) {
				extensionCtx.abort();
				return payload;
			}
		}
		const params = ctx.providerParams;
		const runtimeNotes: ParamCompatNote[] = [];
		let approved = false;
		try {
			const isNum = (v: any) => typeof v === "number" && Number.isFinite(v);
			const rawAPI = typeof ctx.turnAPI === "string" && ctx.turnAPI.trim().length > 0
				? ctx.turnAPI
				: (typeof extensionCtx?.model?.api === "string" ? extensionCtx.model.api : "");
			const effectiveAPI = rawAPI.trim().toLowerCase();
			const addNote = (param: string, action: "mapped" | "omitted" | "clamped", target: string, reason: string) => {
				runtimeNotes.push({ api: effectiveAPI || "unknown", param, action, ...(target ? { target } : {}), reason });
			};
			const modelCap = typeof ctx.modelMaxTokens === "number" && Number.isFinite(ctx.modelMaxTokens) && ctx.modelMaxTokens > 0
				? Math.floor(ctx.modelMaxTokens)
				: 0;
			let maxTokensSource: "provider_default" | "preset" | "model_cap" | "window_default" = "provider_default";
			let explicitPresetMaxApplied = false;
			const clampMaxTokens = (val: number, targetField: string): number => {
				const cleanVal = Math.floor(val);
				if (modelCap > 0 && cleanVal > modelCap) {
					addNote("max_tokens", "clamped", targetField, "max_tokens=" + cleanVal + " 超过模型硬上限 " + modelCap + "，已截断为 " + modelCap);
					maxTokensSource = "model_cap";
					explicitPresetMaxApplied = true;
					return modelCap;
				}
				maxTokensSource = "preset";
				explicitPresetMaxApplied = true;
				return cleanVal;
			};

			if (typeof ctx.promptCacheKey === "string" && ctx.promptCacheKey.length > 0 && "prompt_cache_key" in payload) {
				payload.prompt_cache_key = ctx.promptCacheKey;
			}

			// 1. Protocol-aware sampling parameter mapping (strictly by actual turn API).
			// Never silently raise explicit user max_tokens to accommodate thinking.
			if (params) {
				switch (effectiveAPI) {
					case "google-generative-ai": {
						let cfg = payload.config && typeof payload.config === "object" ? payload.config : null;
						if (!cfg && payload.generationConfig && typeof payload.generationConfig === "object") cfg = payload.generationConfig;
						if (!cfg) {
							addNote("providerParams", "omitted", "", "google-generative-ai 载荷缺少 config/generationConfig，未写入顶层采样字段");
							break;
						}
						if (params.thinkingConfig) cfg.thinkingConfig = params.thinkingConfig;
						if (params.reasoningEffort) {
							addNote("reasoningEffort", "omitted", "", "google-generative-ai 使用 thinkingConfig，不发送 reasoning_effort");
						}
						if (isNum(params.temperature)) cfg.temperature = params.temperature;
						if (isNum(params.top_p)) cfg.topP = params.top_p;
						if (isNum(params.top_k) && params.top_k > 0) cfg.topK = params.top_k;
						if (isNum(params.frequency_penalty)) cfg.frequencyPenalty = params.frequency_penalty;
						if (isNum(params.presence_penalty)) cfg.presencePenalty = params.presence_penalty;
						if (isNum(params.max_tokens) && params.max_tokens > 0) {
							cfg.maxOutputTokens = clampMaxTokens(params.max_tokens, "maxOutputTokens");
						}
						if (Array.isArray(params.stop) && params.stop.length > 0) {
							cfg.stopSequences = params.stop.slice();
							addNote("stop", "mapped", "stopSequences", "google-generative-ai 已将 stop 映射为 stopSequences");
						}
						if (isNum(params.seed) && params.seed >= 0) cfg.seed = params.seed;
						break;
					}
					case "anthropic-messages": {
						// Never allow raw OpenAI Chat fields to pass through to Anthropic Messages.
						delete payload.frequency_penalty;
						delete payload.presence_penalty;
						delete payload.seed;
						delete payload.stop;
						delete payload.reasoning_effort;
						if (params.reasoningEffort) {
							addNote("reasoningEffort", "omitted", "", "anthropic-messages 复用 Pi 原生 thinking 格式，不发送 reasoning_effort");
						}
						if (isNum(params.frequency_penalty)) {
							addNote("frequency_penalty", "omitted", "", "anthropic-messages 不支持 frequency_penalty，已省略以避免严格上游报 400");
						}
						if (isNum(params.presence_penalty)) {
							addNote("presence_penalty", "omitted", "", "anthropic-messages 不支持 presence_penalty，已省略以避免严格上游报 400");
						}
						if (isNum(params.seed) && params.seed >= 0) {
							addNote("seed", "omitted", "", "anthropic-messages 不支持 seed，已省略以避免严格上游报 400");
						}
						const thinkingActive = Boolean(
							payload.thinking && typeof payload.thinking === "object" && payload.thinking.type !== "disabled",
						);
						if (thinkingActive) {
							if (isNum(params.temperature)) {
								addNote("temperature", "omitted", "", "anthropic-messages 启用 thinking 时不覆写 temperature，复用 Pi 原生思考配置");
							}
							if (isNum(params.top_p)) {
								addNote("top_p", "omitted", "", "anthropic-messages 启用 thinking 时不覆写 top_p，复用 Pi 原生思考配置");
							}
							if (isNum(params.top_k) && params.top_k > 0) {
								addNote("top_k", "omitted", "", "anthropic-messages 启用 thinking 时不覆写 top_k，复用 Pi 原生思考配置");
							}
						} else {
							if (isNum(params.temperature)) payload.temperature = params.temperature;
							if (isNum(params.top_p)) payload.top_p = params.top_p;
							if (isNum(params.top_k) && params.top_k > 0) payload.top_k = params.top_k;
						}
						if (isNum(params.max_tokens) && params.max_tokens > 0) {
							const nextMax = clampMaxTokens(params.max_tokens, "max_tokens");
							delete payload.max_completion_tokens;
							delete payload.max_output_tokens;
							payload.max_tokens = nextMax;
						}
						if (Array.isArray(params.stop) && params.stop.length > 0) {
							payload.stop_sequences = params.stop.slice();
							addNote("stop", "mapped", "stop_sequences", "anthropic-messages 已将 stop 映射为 stop_sequences");
						}
						break;
					}
					case "openai-responses":
					case "openai-codex-responses": {
						if (params.reasoningEffort) {
							payload.reasoning = { ...payload.reasoning, effort: params.reasoningEffort };
						}
						if (isNum(params.temperature)) payload.temperature = params.temperature;
						if (isNum(params.top_p)) payload.top_p = params.top_p;
						if (isNum(params.top_k) && params.top_k > 0) {
							addNote("top_k", "omitted", "", effectiveAPI + " 不支持 top_k，已省略");
						}
						if (isNum(params.frequency_penalty)) {
							addNote("frequency_penalty", "omitted", "", effectiveAPI + " 不支持 frequency_penalty，已省略");
						}
						if (isNum(params.presence_penalty)) {
							addNote("presence_penalty", "omitted", "", effectiveAPI + " 不支持 presence_penalty，已省略");
						}
						if (isNum(params.max_tokens) && params.max_tokens > 0) {
							delete payload.max_tokens;
							delete payload.max_completion_tokens;
							payload.max_output_tokens = clampMaxTokens(params.max_tokens, "max_output_tokens");
						}
						if (Array.isArray(params.stop) && params.stop.length > 0) {
							addNote("stop", "omitted", "", effectiveAPI + " 不支持 stop 停止序列，已省略");
						}
						if (isNum(params.seed) && params.seed >= 0) {
							addNote("seed", "omitted", "", effectiveAPI + " 不支持 seed，已省略");
						}
						break;
					}
					case "openai-completions": {
						if (params.reasoningEffort) {
							if (ctx.modelCompat && ctx.modelCompat.supportsReasoningEffort === false) {
								addNote("reasoningEffort", "omitted", "", "当前模型声明不支持 reasoning_effort，已跳过");
							} else {
								payload.reasoning_effort = params.reasoningEffort;
							}
						}
						if (isNum(params.temperature)) payload.temperature = params.temperature;
						if (isNum(params.top_p)) payload.top_p = params.top_p;
						if (isNum(params.top_k) && params.top_k > 0) {
							addNote("top_k", "omitted", "", "openai-completions 不支持 top_k，已省略以避免严格上游报 400");
						}
						if (isNum(params.frequency_penalty)) payload.frequency_penalty = params.frequency_penalty;
						if (isNum(params.presence_penalty)) payload.presence_penalty = params.presence_penalty;
						if (isNum(params.max_tokens) && params.max_tokens > 0) {
							const compatMaxField = typeof ctx.modelCompat?.maxTokensField === "string" ? ctx.modelCompat.maxTokensField.trim() : "";
							const useCompletionTokens =
								compatMaxField === "max_completion_tokens" ||
								(compatMaxField !== "max_tokens" && "max_completion_tokens" in payload);
							if (useCompletionTokens) {
								delete payload.max_tokens;
								delete payload.max_output_tokens;
								payload.max_completion_tokens = clampMaxTokens(params.max_tokens, "max_completion_tokens");
							} else {
								delete payload.max_completion_tokens;
								delete payload.max_output_tokens;
								payload.max_tokens = clampMaxTokens(params.max_tokens, "max_tokens");
							}
						}
						if (Array.isArray(params.stop) && params.stop.length > 0) payload.stop = params.stop.slice();
						if (isNum(params.seed) && params.seed >= 0) payload.seed = params.seed;
						break;
					}
					case "mistral-conversations": {
						const camel =
							"maxTokens" in payload ||
							"safePrompt" in payload ||
							"toolChoice" in payload ||
							"randomSeed" in payload ||
							"topP" in payload;
						if (params.reasoningEffort) {
							addNote("reasoningEffort", "omitted", "", "mistral-conversations 复用 Pi 原生格式，不发送 reasoning_effort");
						}
						if (isNum(params.temperature)) payload.temperature = params.temperature;
						if (isNum(params.top_p)) {
							if (camel) payload.topP = params.top_p;
							else payload.top_p = params.top_p;
						}
						if (isNum(params.top_k) && params.top_k > 0) {
							addNote("top_k", "omitted", "", "mistral-conversations 不支持 top_k，已省略");
						}
						if (isNum(params.frequency_penalty)) {
							if (camel) payload.frequencyPenalty = params.frequency_penalty;
							else payload.frequency_penalty = params.frequency_penalty;
						}
						if (isNum(params.presence_penalty)) {
							if (camel) payload.presencePenalty = params.presence_penalty;
							else payload.presence_penalty = params.presence_penalty;
						}
						if (isNum(params.max_tokens) && params.max_tokens > 0) {
							const targetField = camel ? "maxTokens" : "max_tokens";
							const nextMax = clampMaxTokens(params.max_tokens, targetField);
							if (camel) {
								delete payload.max_tokens;
								delete payload.max_completion_tokens;
								delete payload.max_output_tokens;
								payload.maxTokens = nextMax;
							} else {
								delete payload.maxTokens;
								delete payload.max_completion_tokens;
								delete payload.max_output_tokens;
								payload.max_tokens = nextMax;
							}
						}
						if (Array.isArray(params.stop) && params.stop.length > 0) payload.stop = params.stop.slice();
						if (isNum(params.seed) && params.seed >= 0) {
							delete payload.seed;
							if (camel) {
								payload.randomSeed = params.seed;
								addNote("seed", "mapped", "randomSeed", "mistral-conversations 已将 seed 映射为 randomSeed");
							} else {
								payload.random_seed = params.seed;
								addNote("seed", "mapped", "random_seed", "mistral-conversations 已将 seed 映射为 random_seed");
							}
						}
						break;
					}
					default: {
						// Unknown or unset API: never guess "non-Gemini => Chat".
						const label = effectiveAPI || "unknown";
						if (params.reasoningEffort) addNote("reasoningEffort", "omitted", "", "未知或未确认协议 " + label + "，未透传 reasoningEffort");
						if (params.thinkingConfig) addNote("thinkingConfig", "omitted", "", "未知或未确认协议 " + label + "，未透传 thinkingConfig");
						if (isNum(params.temperature)) addNote("temperature", "omitted", "", "未知或未确认协议 " + label + "，未透传 temperature");
						if (isNum(params.top_p)) addNote("top_p", "omitted", "", "未知或未确认协议 " + label + "，未透传 top_p");
						if (isNum(params.top_k) && params.top_k > 0) addNote("top_k", "omitted", "", "未知或未确认协议 " + label + "，未透传 top_k");
						if (isNum(params.frequency_penalty)) addNote("frequency_penalty", "omitted", "", "未知或未确认协议 " + label + "，未透传 frequency_penalty");
						if (isNum(params.presence_penalty)) addNote("presence_penalty", "omitted", "", "未知或未确认协议 " + label + "，未透传 presence_penalty");
						if (isNum(params.max_tokens) && params.max_tokens > 0) addNote("max_tokens", "omitted", "", "未知或未确认协议 " + label + "，未透传 max_tokens");
						if (Array.isArray(params.stop) && params.stop.length > 0) addNote("stop", "omitted", "", "未知或未确认协议 " + label + "，未透传 stop");
						if (isNum(params.seed) && params.seed >= 0) addNote("seed", "omitted", "", "未知或未确认协议 " + label + "，未透传 seed");
						break;
					}
				}
			}

			// 2. Unified post-mapping clamping: model hard cap first, then window
			// default reply cap (only when no explicit preset max_tokens was applied).
			const replySlots: Array<[any, string]> = [
				[payload, "max_completion_tokens"],
				[payload, "max_output_tokens"],
				[payload, "max_tokens"],
				[payload, "maxTokens"],
				[payload.config, "maxOutputTokens"],
				[payload.generationConfig, "maxOutputTokens"],
			];
			if (modelCap > 0) {
				for (const [obj, key] of replySlots) {
					if (obj && Number.isSafeInteger(obj[key]) && obj[key] > modelCap) {
						obj[key] = modelCap;
						if (maxTokensSource === "provider_default") {
							maxTokensSource = "model_cap";
						}
					}
				}
			}
			const limit = ctx.defaultReplyLimit;
			if (!singleBatch && !explicitPresetMaxApplied && limit && limit > 0) {
				const hasTools = !!(payload.tools?.length || payload.config?.tools?.length || payload.generationConfig?.tools?.length);
				const estTools = hasTools ? Math.min(512, Math.floor(limit / 8)) : 0;
				const estMargin = Math.max(128, Math.floor((limit + 19) / 20));
				const payloadBytes = Buffer.byteLength(JSON.stringify(payload), "utf8");
				const estInput = payloadBytes > 0 ? 1 + Math.floor((payloadBytes - 1) / 3) : 0;
				const availableForReply = limit - estInput - estTools - estMargin;
				for (const [obj, key] of replySlots) {
					if (!obj || !Number.isSafeInteger(obj[key]) || obj[key] <= 0) {
						continue;
					}
					let nextVal = obj[key];
					if (nextVal >= limit) {
						const quarter = Math.floor(limit / 4);
						if (quarter > 0) {
							nextVal = quarter;
						}
					}
					const minDefaultReply = Math.max(1, Math.min(nextVal, Math.min(2048, Math.floor(limit / 4))));
					if (nextVal > availableForReply && availableForReply >= minDefaultReply) {
						nextVal = availableForReply;
					}
					if (nextVal !== obj[key]) {
						obj[key] = nextVal;
						maxTokensSource = "window_default";
					}
				}
			}

			// 3. Post-clamping final combination validation BEFORE /budget and BEFORE
			// every outbound request (initial + tool-continuation). Never silently raise
			// user/window limits, rewrite thinking level/budget, or relax budget.
			const finalReply =
				payload.max_completion_tokens ??
				payload.max_output_tokens ??
				payload.max_tokens ??
				payload.maxTokens ??
				payload.config?.maxOutputTokens ??
				payload.generationConfig?.maxOutputTokens;
			const finalReplyNum = isNum(finalReply) ? Math.floor(finalReply) : 0;

			const anthropicThinkingActive = Boolean(
				payload.thinking && typeof payload.thinking === "object" && payload.thinking.type !== "disabled",
			);
			const anthropicThinkingBudget =
				anthropicThinkingActive && isNum(payload.thinking.budget_tokens) && payload.thinking.budget_tokens > 0
					? Math.floor(payload.thinking.budget_tokens)
					: 0;
			if (anthropicThinkingBudget > 0 && finalReplyNum <= anthropicThinkingBudget) {
				await callBridge("/pre-send-reject", {
					turn: ctx.budgetTurn || 0,
					api: effectiveAPI || "anthropic-messages",
					code: "thinking_budget_conflict",
					maxTokens: finalReplyNum,
					thinkingBudget: anthropicThinkingBudget,
					source: maxTokensSource,
					window: limit && limit > 0 ? limit : 0,
					modelMaxTokens: modelCap,
				}).catch(() => {});
				return payload;
			}

			if (effectiveAPI === "google-generative-ai") {
				const cfg = (payload.config && typeof payload.config === "object")
					? payload.config
					: (payload.generationConfig && typeof payload.generationConfig === "object" ? payload.generationConfig : null);
				const geminiThinkingBudget =
					cfg?.thinkingConfig && isNum(cfg.thinkingConfig.thinkingBudget) && cfg.thinkingConfig.thinkingBudget > 0
						? Math.floor(cfg.thinkingConfig.thinkingBudget)
						: 0;
				if (geminiThinkingBudget > 0 && finalReplyNum > 0 && finalReplyNum <= geminiThinkingBudget) {
					await callBridge("/pre-send-reject", {
						turn: ctx.budgetTurn || 0,
						api: effectiveAPI,
						code: "thinking_budget_conflict",
						maxTokens: finalReplyNum,
						thinkingBudget: geminiThinkingBudget,
						source: maxTokensSource,
						window: limit && limit > 0 ? limit : 0,
						modelMaxTokens: modelCap,
					}).catch(() => {});
					return payload;
				}
			}

			// 4. Report sanitized compatibility notes after final validation succeeds.
			if (runtimeNotes.length > 0) {
				await callBridge("/compat-notes", { notes: runtimeNotes }).catch(() => {});
			}

			// 5. Enforce host context budget gate before sending.
			if (ctx?.budgetTurn || singleBatch) {
				const result = await callBridge<{ allow: boolean }>("/budget", {
					turn: ctx.budgetTurn,
					bytes: Buffer.byteLength(JSON.stringify(payload), "utf8"),
					reply: Number.isSafeInteger(finalReplyNum) && finalReplyNum > 0 ? finalReplyNum : 0,
					tools: !!(payload.tools?.length || payload.config?.tools?.length || payload.generationConfig?.tools?.length),
				});
				if (result?.allow !== true) {
					return payload;
				}
			}

			approved = true;
			return payload;
		} finally {
			// Pi catches extension errors. Abort explicitly if any check refused
			// the final payload or an authenticated check could not complete.
			if (!approved) {
				extensionCtx.abort();
			}
		}
	});

	// 2. Prepend authoritative Pi-Tavern turn/swipe history and append dynamic tail
	// context to the current user message. Pi drops extra mid-conversation system
	// messages during provider serialization, so the tail is carried on the latest
	// user message (the direct kernel keeps it as a separate system message).
	pi.on("context", async (event) => {
		const ctx = cachedTurnCtx ?? (await callBridge<BridgeTurnContext>("/turn-context").catch(() => null));
		if (!ctx || !ctx.active) {
			return undefined;
		}
		if (ctx.strictView === true) {
			const msgs = Array.isArray(event.messages) ? event.messages : [];
			const userIdx = msgs.findIndex((m: any) => m && m.role === "user" && (typeof m.content === "string" || Array.isArray(m.content)));
			if (userIdx < 0) {
				return { messages: [] };
			}
			const turnUser: any = { ...msgs[userIdx] };
			if (ctx.tailContext) {
				if (typeof turnUser.content === "string") {
					turnUser.content = turnUser.content + "\n\n" + ctx.tailContext;
				} else if (Array.isArray(turnUser.content)) {
					turnUser.content = [...turnUser.content, { type: "text", text: "\n\n" + ctx.tailContext }];
				}
			}
			const out: any[] = [turnUser];
			const allowedSet = strictAllowedSet(ctx);
			if (allowedSet.size > 0) {
				const allowedCallIds = new Set<string>();
				for (let i = userIdx + 1; i < msgs.length; i++) {
					const m = msgs[i];
					if (!m || typeof m !== "object") continue;
					if (m.role === "assistant") {
						let kept = false;
						const nextMsg: any = { ...m };
						if (Array.isArray(m.content)) {
							const filteredBlocks = m.content.filter((b: any) => {
								if (!b || typeof b !== "object") return false;
								if (b.type === "toolCall" || b.type === "tool_use") {
									const bName = typeof b.name === "string" ? b.name : "";
									if (bName && allowedSet.has(bName)) {
										if (typeof b.id === "string" && b.id) allowedCallIds.add(b.id);
										return true;
									}
									return false;
								}
								return true;
							});
							if (filteredBlocks.some((b: any) => b && (b.type === "toolCall" || b.type === "tool_use"))) {
								nextMsg.content = filteredBlocks;
								kept = true;
							}
						}
						if (Array.isArray(m.tool_calls) && m.tool_calls.length > 0) {
							const filteredCalls = m.tool_calls.filter((tc: any) => {
								const fnName = typeof tc?.function?.name === "string" ? tc.function.name : (typeof tc?.name === "string" ? tc.name : "");
								if (fnName && allowedSet.has(fnName)) {
									if (typeof tc?.id === "string" && tc.id) allowedCallIds.add(tc.id);
									return true;
								}
								return false;
							});
							if (filteredCalls.length > 0) {
								nextMsg.tool_calls = filteredCalls;
								kept = true;
							} else {
								delete nextMsg.tool_calls;
							}
						}
						if (kept) {
							out.push(nextMsg);
						}
					} else if (m.role === "toolResult" || m.role === "tool") {
						const tName = typeof m.toolName === "string" ? m.toolName : (typeof m.name === "string" ? m.name : "");
						const callId = typeof m.toolCallId === "string" ? m.toolCallId : (typeof m.tool_call_id === "string" ? m.tool_call_id : "");
						if (tName && allowedSet.has(tName)) {
							out.push(m);
						} else if (!tName && callId && allowedCallIds.has(callId)) {
							out.push(m);
						}
					}
				}
			}
			return { messages: out };
		}
		const currentMsgs = Array.isArray(event.messages) ? [...event.messages] : [];
		if (ctx.tailContext && currentMsgs.length > 0 && currentMsgs[0]?.role === "user") {
			const first = { ...currentMsgs[0] };
			if (typeof first.content === "string") {
				first.content = first.content + "\n\n" + ctx.tailContext;
			} else if (Array.isArray(first.content)) {
				first.content = [...first.content, { type: "text", text: "\n\n" + ctx.tailContext }];
			}
			currentMsgs[0] = first;
		}
		const history = Array.isArray(ctx.historyMessages) ? ctx.historyMessages : [];
		if (history.length === 0 && !ctx.tailContext) {
			return undefined;
		}
		return { messages: [...history, ...currentMsgs] };
	});

	// 3. Register the exact Tavern host tool contract used by the direct kernel.
	// The underlying schemas are embedded from internal/toolcontract so both
	// kernels expose identical names, descriptions and JSON parameter schemas.
	for (const spec of TAVERN_TOOL_SPECS) {
		pi.registerTool({
			name: spec.name,
			label: spec.label,
			description: spec.description,
			parameters: spec.parameters,
			async execute(_id: string, params: any) {
				// Preserve Pi's model-issued tool call id so the host can enforce
				// runId+callId idempotency and reject conflicting arguments.
				const payload = Object.assign({}, params || {}, { callId: String(_id || "") });
				const out = await callBridge<{ result: string; isError?: boolean }>("/tool/" + spec.name, payload);
				return {
					content: [{ type: "text", text: String(out.result ?? "") }],
					details: { tool: spec.name },
					...(out.isError ? { isError: true } : {}),
				};
			},
		});
	}
}
`

// BridgeExtensionTS is materialized to <dataDir>/tavern-rpc-bridge.ts and loaded
// into the isolated Pi runtime. It never modifies any file inside ~/.pi/agent.
// The model-facing tool specs are generated from internal/toolcontract.
var BridgeExtensionTS = strings.Replace(
	strings.Replace(bridgeExtensionTemplate, "__TAVERN_TOOL_SPECS_JSON__", toolcontract.BridgeSpecsJSON(), 1),
	"__TAVERN_STRICT_TOOL_SPECS_JSON__", toolcontract.StrictBridgeSpecsJSON(), 1,
)
