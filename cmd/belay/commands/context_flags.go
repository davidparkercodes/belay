package commands

import (
	"github.com/davidparkercodes/belay/internal/schema"

	"github.com/spf13/cobra"
)

func addContextFlags(cmd *cobra.Command) {
	cmd.Flags().String("model", "", "Model that produced this (e.g. the agent's model id)")
	cmd.Flags().String("effort", "", "Reasoning effort level the agent ran at")
	cmd.Flags().String("agent-id", "", "Subagent id, when a subagent made the change")
	cmd.Flags().String("agent-type", "", "Subagent type or role")
	cmd.Flags().String("parent-session", "", "Session that spawned this one (subagent lineage)")
	cmd.Flags().String("edit-tool", "", "Tool that made the change (e.g. Edit, Write, Bash)")
}

func readContextFlags(cmd *cobra.Command) schema.Context {
	get := func(name string) string {
		v, _ := cmd.Flags().GetString(name)
		return v
	}
	return schema.Context{
		Model:           get("model"),
		Effort:          get("effort"),
		AgentID:         get("agent-id"),
		AgentType:       get("agent-type"),
		ParentSessionID: get("parent-session"),
		EditTool:        get("edit-tool"),
	}
}
