package pirpc

import (
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

const bridgeExtensionTemplate = `import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

interface BridgeTurnContext {
	active: boolean;
	systemPrompt: string;
	historyMessages: any[];
	tailContext: string;
	hasCardLore: boolean;
	hasMVU: boolean;
	hasRecall: boolean;
	hasPresetTools: boolean;
}

const TAVERN_TOOL_SPECS: any[] = __TAVERN_TOOL_SPECS_JSON__;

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
			if (cachedTurnCtx) {
				const active = new Set<string>(pi.getActiveTools());
				const hadPresetTool = active.has("preset_tool");
				if (cachedTurnCtx.active && cachedTurnCtx.hasPresetTools) {
					active.add("preset_tool");
				} else {
					active.delete("preset_tool");
				}
				if (active.has("preset_tool") !== hadPresetTool) {
					pi.setActiveTools(Array.from(active));
				}
			}
			if (cachedTurnCtx && cachedTurnCtx.active && typeof cachedTurnCtx.systemPrompt === "string") {
				return { systemPrompt: cachedTurnCtx.systemPrompt };
			}
		} catch (_err) {
			cachedTurnCtx = null;
		}
		return undefined;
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
				const out = await callBridge<{ result: string; isError?: boolean }>("/tool/" + spec.name, params);
				return {
					content: [{ type: "text", text: String(out.result ?? "") }],
					details: { tool: spec.name },
				};
			},
		});
	}
}
`

// BridgeExtensionTS is materialized to <dataDir>/tavern-rpc-bridge.ts and loaded
// into the isolated Pi runtime. It never modifies any file inside ~/.pi/agent.
// The model-facing tool specs are generated from internal/toolcontract.
var BridgeExtensionTS = strings.Replace(bridgeExtensionTemplate, "__TAVERN_TOOL_SPECS_JSON__", toolcontract.BridgeSpecsJSON(), 1)
