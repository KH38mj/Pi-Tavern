package pirpc

// BridgeExtensionTS is materialized to <dataDir>/tavern-rpc-bridge.ts and loaded
// into the host's native `pi --mode rpc --no-builtin-tools --sysprompt none --no-session -e ...`
// runtime. It never modifies any file inside ~/.pi/agent.
const BridgeExtensionTS = `import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

interface BridgeTurnContext {
	active: boolean;
	systemPrompt: string;
	historyMessages: any[];
	tailContext: string;
	hasCardLore: boolean;
	hasMVU: boolean;
	hasRecall: boolean;
}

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

	// 1. Override system prompt cleanly for the active character card / scratchpad
	pi.on("before_agent_start", async () => {
		try {
			cachedTurnCtx = await callBridge<BridgeTurnContext>("/turn-context");
			if (cachedTurnCtx && cachedTurnCtx.active && typeof cachedTurnCtx.systemPrompt === "string") {
				return { systemPrompt: cachedTurnCtx.systemPrompt };
			}
		} catch (_err) {
			cachedTurnCtx = null;
		}
		return undefined;
	});

	// 2. Prepend authoritative Pi-Tavern turn/swipe history (including Greeting #0 and depth WorldInfo)
	// and append dynamic tail context to the current user message while preserving multi-step tool calls.
	pi.on("context", async (event) => {
		const ctx = cachedTurnCtx ?? (await callBridge<BridgeTurnContext>("/turn-context").catch(() => null));
		if (!ctx || !ctx.active) {
			return undefined;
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

	// 3. Register Tavern-specialized tools alongside native Pi extensions (web_explore, fetch_content, etc.)
	pi.registerTool({
		name: "card_lore",
		label: "Card Lore",
		description: "Search the active character card's WorldInfo / lorebook entries by keyword when you need background lore details.",
		parameters: Type.Object({
			query: Type.String({ description: "Keyword or topic to search in the card's lorebook" }),
		}),
		async execute(_id, params) {
			const out = await callBridge<{ result: string; isError?: boolean }>("/tool/card_lore", params);
			return {
				content: [{ type: "text", text: String(out.result ?? "") }],
				details: { tool: "card_lore" },
			};
		},
	});

	pi.registerTool({
		name: "update_vars",
		label: "Update Variables",
		description: "Read or update the active character card's session / MVU stat_data variables so the right-side status panel stays synchronized.",
		parameters: Type.Object({
			updates: Type.Record(Type.String(), Type.Any(), {
				description: "Key-value variable map (supports dot paths such as stat_data.HP or top-level keys)",
			}),
		}),
		async execute(_id, params) {
			const out = await callBridge<{ result: string; isError?: boolean }>("/tool/update_vars", params);
			return {
				content: [{ type: "text", text: String(out.result ?? "") }],
				details: { tool: "update_vars" },
			};
		},
	});

	pi.registerTool({
		name: "memory_store",
		label: "Memory Store",
		description: "Search, save or forget long-term story memories and important facts across turns and chapters.",
		parameters: Type.Object({
			action: Type.Union([Type.Literal("search"), Type.Literal("save"), Type.Literal("forget")], { description: "search, save or forget" }),
			query: Type.Optional(Type.String({ description: "Search keywords when action is search" })),
			category: Type.Optional(Type.String({ description: "Memory category when action is save, e.g. promise / event / fact" })),
			content: Type.Optional(Type.String({ description: "One-sentence fact to remember when action is save" })),
			id: Type.Optional(Type.Number({ description: "Memory id to remove when action is forget" })),
		}),
		async execute(_id, params) {
			const out = await callBridge<{ result: string; isError?: boolean }>("/tool/memory_store", params);
			return {
				content: [{ type: "text", text: String(out.result ?? "") }],
				details: { tool: "memory_store" },
			};
		},
	});

	pi.registerTool({
		name: "preset_tool",
		label: "Preset Tool",
		description: "Invoke a preset-defined custom tool by name. Only use names listed under <available_preset_tools> in the system prompt, and pass their arguments object as the arguments field.",
		parameters: Type.Object({
			name: Type.String({ description: "Preset tool name from <available_preset_tools>" }),
			arguments: Type.Optional(Type.Record(Type.String(), Type.Any(), { description: "Arguments object matching the preset tool parameters" })),
		}),
		async execute(_id, params) {
			const out = await callBridge<{ result: string; isError?: boolean }>("/tool/preset_tool", params);
			return {
				content: [{ type: "text", text: String(out.result ?? "") }],
				details: { tool: "preset_tool", name: params.name },
			};
		},
	});

	pi.registerTool({
		name: "recall_history",
		label: "Recall History",
		description: "Retrieve verbatim archived floor transcripts by floor range or keyword search when referencing events from earlier chapters.",
		parameters: Type.Object({
			start_floor: Type.Optional(Type.Number({ description: "1-based start floor number (optional)" })),
			end_floor: Type.Optional(Type.Number({ description: "1-based end floor number (optional)" })),
			query: Type.Optional(Type.String({ description: "Keyword query across archived floors (optional)" })),
		}),
		async execute(_id, params) {
			const out = await callBridge<{ result: string; isError?: boolean }>("/tool/recall_history", params);
			return {
				content: [{ type: "text", text: String(out.result ?? "") }],
				details: { tool: "recall_history" },
			};
		},
	});
}
`
