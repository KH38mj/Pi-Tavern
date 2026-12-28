package pirpc

import (
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

const bridgeExtensionTemplate = `import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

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

	function stripDisabledToolsOnTarget(target: any, disabledSet: Set<string>): boolean {
		if (!target || typeof target !== "object" || disabledSet.size === 0) return true;
		if (Array.isArray(target.tools)) {
			const kept: any[] = [];
			for (const item of target.tools) {
				if (!item || typeof item !== "object") continue;
				if (item.type === "function" && item.function && typeof item.function.name === "string") {
					if (disabledSet.has(item.function.name)) continue;
					kept.push(item);
				} else if (item.type === "function" && typeof item.name === "string") {
					if (disabledSet.has(item.name)) continue;
					kept.push(item);
				} else if (Array.isArray(item.functionDeclarations)) {
					const decls = item.functionDeclarations.filter(
						(d: any) => d && typeof d === "object" && typeof d.name === "string" && !disabledSet.has(d.name),
					);
					if (decls.length > 0) {
						kept.push({ ...item, functionDeclarations: decls });
					}
				} else {
					kept.push(item);
				}
			}
			if (kept.length > 0) {
				target.tools = kept;
			} else {
				delete target.tools;
			}
		}
		if (Array.isArray(target.functionDeclarations)) {
			const decls = target.functionDeclarations.filter(
				(d: any) => d && typeof d === "object" && typeof d.name === "string" && !disabledSet.has(d.name),
			);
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
		if (Array.isArray(target.tools)) {
			const kept: any[] = [];
			for (const item of target.tools) {
				if (!item || typeof item !== "object") continue;
				if (item.type === "function" && item.function && typeof item.function.name === "string") {
					const name = item.function.name;
					if (!allowedSet.has(name)) continue;
					const spec = TAVERN_STRICT_SPEC_MAP.get(name);
					if (spec) {
						item.function = {
							...item.function,
							description: spec.description,
							parameters: spec.parameters,
						};
					}
					kept.push(item);
				} else if (item.type === "function" && typeof item.name === "string") {
					const name = item.name;
					if (!allowedSet.has(name)) continue;
					const spec = TAVERN_STRICT_SPEC_MAP.get(name);
					if (spec) {
						item.description = spec.description;
						item.parameters = spec.parameters;
					}
					kept.push(item);
				} else if (Array.isArray(item.functionDeclarations)) {
					const decls: any[] = [];
					for (const decl of item.functionDeclarations) {
						if (!decl || typeof decl !== "object" || typeof decl.name !== "string") continue;
						if (!allowedSet.has(decl.name)) continue;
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
		if (Array.isArray(target.functionDeclarations)) {
			const decls: any[] = [];
			for (const decl of target.functionDeclarations) {
				if (!decl || typeof decl !== "object" || typeof decl.name !== "string") continue;
				if (!allowedSet.has(decl.name)) continue;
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
		// Verify no disallowed tools remain on target.
		if (Array.isArray(target.tools)) {
			for (const item of target.tools) {
				if (item?.type === "function" && item?.function?.name) {
					if (!allowedSet.has(item.function.name)) return false;
				} else if (item?.type === "function" && item?.name) {
					if (!allowedSet.has(item.name)) return false;
				} else if (Array.isArray(item?.functionDeclarations)) {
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
						}
					}
					const hasTools = payload.tools !== undefined || payload.toolConfig !== undefined ||
						payload.config?.tools !== undefined || payload.config?.toolConfig !== undefined ||
						payload.generationConfig?.tools !== undefined || payload.generationConfig?.toolConfig !== undefined;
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
		} else {
			const disabledSet = disabledToolSet(ctx);
			if (disabledSet.size > 0) {
				try {
					for (const target of [payload, payload.config, payload.generationConfig]) {
						stripDisabledToolsOnTarget(target, disabledSet);
					}
				} catch (_err) {
					extensionCtx.abort();
					return payload;
				}
			}
		}
		const params = ctx.providerParams;
		try {
			if (typeof ctx.promptCacheKey === "string" && ctx.promptCacheKey.length > 0 && "prompt_cache_key" in payload) {
				payload.prompt_cache_key = ctx.promptCacheKey;
			}
			if (!params) return payload;
			const isNum = (v: any) => typeof v === "number" && Number.isFinite(v);
			// Google Generative AI (Pi's google-generative-ai payload shape): sampling
			// belongs in config with the SDK's camelCase fields; top-level Chat
			// Completions keys are ignored during HTTP serialization.
			if (Array.isArray(payload.contents)) {
				let cfg = payload.config && typeof payload.config === "object" ? payload.config : null;
				if (!cfg && payload.generationConfig && typeof payload.generationConfig === "object") cfg = payload.generationConfig;
				if (!cfg) return payload;
				if (params.thinkingConfig) cfg.thinkingConfig = params.thinkingConfig;
				if (isNum(params.temperature)) cfg.temperature = params.temperature;
				if (isNum(params.top_p)) cfg.topP = params.top_p;
				if (isNum(params.top_k) && params.top_k > 0) cfg.topK = params.top_k;
				if (isNum(params.frequency_penalty)) cfg.frequencyPenalty = params.frequency_penalty;
				if (isNum(params.presence_penalty)) cfg.presencePenalty = params.presence_penalty;
				if (isNum(params.max_tokens) && params.max_tokens > 0) cfg.maxOutputTokens = params.max_tokens;
				if (Array.isArray(params.stop) && params.stop.length > 0) cfg.stopSequences = params.stop.slice();
				if (isNum(params.seed) && params.seed >= 0) cfg.seed = params.seed;
				return payload;
			}
			if (params.reasoningEffort) {
				if (Array.isArray(payload.input) || typeof payload.input === "string") {
					payload.reasoning = { ...payload.reasoning, effort: params.reasoningEffort };
				} else if (Array.isArray(payload.messages)) {
					payload.reasoning_effort = params.reasoningEffort;
				}
			}
			if (isNum(params.temperature)) payload.temperature = params.temperature;
			if (isNum(params.top_p)) payload.top_p = params.top_p;
			if (isNum(params.frequency_penalty)) payload.frequency_penalty = params.frequency_penalty;
			if (isNum(params.presence_penalty)) payload.presence_penalty = params.presence_penalty;
			if (isNum(params.max_tokens) && params.max_tokens > 0) {
				if (Array.isArray(payload.input) || "max_output_tokens" in payload) {
					delete payload.max_tokens;
					delete payload.max_completion_tokens;
					payload.max_output_tokens = params.max_tokens;
				} else {
					delete payload.max_completion_tokens;
					delete payload.max_output_tokens;
					payload.max_tokens = params.max_tokens;
				}
			}
			if (Array.isArray(params.stop) && params.stop.length > 0) payload.stop = params.stop.slice();
			if (isNum(params.seed) && params.seed >= 0) payload.seed = params.seed;
			return payload;
		} finally {
			// Pi catches extension errors. Abort explicitly if the host refuses
			// the final payload or the authenticated check cannot complete.
			if (ctx?.budgetTurn || singleBatch) {
				let allowed = false;
				try {
					const limit = ctx.defaultReplyLimit;
					if (!singleBatch && limit && limit > 0) {
						for (const [obj, key] of [[payload, "max_completion_tokens"], [payload, "max_output_tokens"], [payload, "max_tokens"], [payload.config, "maxOutputTokens"], [payload.generationConfig, "maxOutputTokens"]]) {
							if (obj && Number.isSafeInteger(obj[key]) && obj[key] >= limit) obj[key] = Math.floor(limit / 4);
						}
					}
					const reply = payload.max_completion_tokens ?? payload.max_output_tokens ?? payload.max_tokens ?? payload.config?.maxOutputTokens ?? payload.generationConfig?.maxOutputTokens;
					const result = await callBridge<{allow: boolean}>("/budget", {
						turn: ctx.budgetTurn, bytes: Buffer.byteLength(JSON.stringify(payload), "utf8"),
						reply: Number.isSafeInteger(reply) && reply > 0 ? reply : 0, tools: !!payload.tools?.length,
					});
					allowed = result?.allow === true;
				} finally {
					if (!allowed) extensionCtx.abort();
				}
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
