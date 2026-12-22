// Card-script bridge policy: source-based fixed allowlists plus the paid LLM
// capability gate. This module stays pure so the policy is one seam instead of
// per-handler checks in app.js.

const BRIDGE_UNTRUSTED_ALLOWED = new Set([
  'pi-tavern-vars', 'pi-tavern-stop', 'pi-tavern-toast', 'pi-tavern-storage',
  'pi-tavern-relay-event', 'pi-tavern-inline-height', 'pi-tavern-pointermove'
]);

// Sandboxed script-host keeps only local session/lore/variable/UI capabilities.
// Paid LLM types are classified before this allowlist and never pass in sandboxed mode.
const BRIDGE_SCRIPT_HOST_ALLOWED = new Set([
  ...BRIDGE_UNTRUSTED_ALLOWED,
  'pi-tavern-host-active',
  'pi-tavern-script-buttons',
  'pi-tavern-create-msgs',
  'pi-tavern-set-msgs',
  'pi-tavern-delete-msgs',
  'pi-tavern-worldbook-update',
  'pi-tavern-slash'
]);

export function isTrustedBridgePolicy(settings) {
  return settings?.cardScriptPolicy === 'trusted';
}

const generationTypes = new Map([
  ['pi-tavern-send', 'llm.send'], ['pi-tavern-trigger', 'llm.trigger'],
  ['pi-tavern-generate-raw', 'llm.generate_raw']
]);

// Never retain a frame-provided name in audit, toast or deduplication state.
export function auditType(type) {
  return BRIDGE_SCRIPT_HOST_ALLOWED.has(type) || generationTypes.has(type) ? type : 'unknown';
}

// The policy and the executor must share exactly one parser, including pipes.
export function slashGeneration(cmd) {
  if (typeof cmd !== 'string') return null;
  const text = cmd.trim();
  if (/^\/(trigger|continue)\b/i.test(text)) return { action: 'trigger' };
  const send = /^\/(?:send|sendas\s+\S+)\s+([\s\S]+)$/i.exec(text);
  return send ? { action: 'send', text: send[1] } : null;
}

export function bridgeLlmCapability(type, parsed) {
  return type === 'pi-tavern-slash' && parsed ? 'llm.slash' : generationTypes.get(type);
}

export function bridgeIngressAllowed(policy, role, type) {
  if (policy === 'trusted') return true;
  if (role === 'script-host') return BRIDGE_SCRIPT_HOST_ALLOWED.has(type);
  return BRIDGE_UNTRUSTED_ALLOWED.has(type);
}
