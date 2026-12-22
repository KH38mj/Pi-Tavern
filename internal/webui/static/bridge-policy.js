// Card-script bridge policy: source-based fixed allowlists plus the paid LLM
// capability gate. This module stays pure so the policy is one seam instead of
// per-handler checks in app.js.

export const BRIDGE_UNTRUSTED_ALLOWED = new Set([
  'pi-tavern-vars', 'pi-tavern-stop', 'pi-tavern-toast', 'pi-tavern-storage',
  'pi-tavern-relay-event', 'pi-tavern-inline-height', 'pi-tavern-pointermove'
]);

// Sandboxed script-host keeps only local session/lore/variable/UI capabilities.
// Paid LLM types are classified before this allowlist and never pass in sandboxed mode.
export const BRIDGE_SCRIPT_HOST_ALLOWED = new Set([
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

export function bridgeSlashGenerates(cmd) {
  return /^\/(?:trigger|continue|send|sendas)(?:\s|$)/i.test(String(cmd ?? '').trim());
}

export function bridgeLlmCapability(type, cmd) {
  if (type === 'pi-tavern-send') return 'llm.send';
  if (type === 'pi-tavern-trigger') return 'llm.trigger';
  if (type === 'pi-tavern-generate-raw') return 'llm.generate_raw';
  if (type === 'pi-tavern-slash' && bridgeSlashGenerates(cmd)) return 'llm.slash';
  return '';
}

export function bridgeIngressAllowed(policy, role, type) {
  if (policy === 'trusted') return true;
  if (role === 'script-host') return BRIDGE_SCRIPT_HOST_ALLOWED.has(type);
  return BRIDGE_UNTRUSTED_ALLOWED.has(type);
}
