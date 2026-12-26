package agent

import "github.com/pi-tavern/pi-tavern/internal/toolcontract"

const (
	toolCardLore        = toolcontract.ToolCardLore
	toolUpdateVars      = toolcontract.ToolUpdateVars
	toolMemoryStore     = toolcontract.ToolMemoryStore
	toolRecallHistory   = toolcontract.ToolRecallHistory
	toolWorkspaceList   = toolcontract.ToolWorkspaceList
	toolWorkspaceRead   = toolcontract.ToolWorkspaceRead
	toolWorkspaceSearch = toolcontract.ToolWorkspaceSearch
)

// toolSpec is the Tavern host tool contract shared with the Pi RPC bridge.
type toolSpec = toolcontract.Spec

func canonicalToolSpecs() []toolSpec { return toolcontract.HostSpecs() }

func isHostToolName(name string) bool { return toolcontract.IsHostToolName(name) }

func openAIToolDefs() []map[string]any { return toolcontract.OpenAIToolDefs() }
