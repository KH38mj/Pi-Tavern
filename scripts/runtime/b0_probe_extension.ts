// B0 distribution probe extension. No filesystem, network or shell access.
// Registering a command lets the RPC client verify that the trusted extension
// shipped in the runtime tree was actually discovered and evaluated.
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

export default function (pi: ExtensionAPI) {
	pi.registerCommand("b0-probe", {
		description: "Distribution probe: confirms the bundled test extension loaded",
		handler: async () => {
			// Intentionally does nothing. B0 never sends a model prompt.
		},
	});
}
