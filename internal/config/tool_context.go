package config

import (
	"github.com/gastownhall/gascity/internal/processenv"
	"github.com/gastownhall/gascity/internal/runtime"
)

// ToolContextOn reports whether the configuration sets [runtime.ToolContextEnv]
// to "1" anywhere that reaches a session's environment. While it does not, the
// city installs no tool hook, leaves no message for one and looks for none.
func (c *City) ToolContextOn() bool {
	if c == nil {
		return false
	}
	if value, _ := toolContextValue(c.Workspace.Env); value == "1" {
		return true
	}
	for _, provider := range c.Providers {
		if value, _ := toolContextValue(provider.Env); value == "1" {
			return true
		}
	}
	for i := range c.Agents {
		if value, _ := toolContextValue(c.Agents[i].Env); value == "1" {
			return true
		}
	}
	for _, upstream := range c.Upstreams {
		if value, _ := toolContextValue(upstream.Env); value == "1" {
			return true
		}
	}
	return false
}

// SessionToolContextOn reports whether a session of agent starts with
// [runtime.ToolContextEnv] set to "1". The layers and their order are those of
// the session's environment: workspace, provider, agent, upstream. provider is
// the session's own, for one that was started from a provider and has no agent.
//
// A session that runs already can have been started before the configuration was
// changed, so its own environment has to say the same.
func (c *City) SessionToolContextOn(agent Agent, provider string) bool {
	if !c.ToolContextOn() {
		return false
	}
	if agent.Provider == "" {
		agent.Provider = provider
	}
	layers := []map[string]string{c.Workspace.Env}
	found := func(name string) (string, error) { return name, nil }
	if resolved, err := ResolveProvider(&agent, &c.Workspace, c.Providers, found); err == nil {
		layers = append(layers, resolved.Env)
	}
	layers = append(layers, agent.Env, c.Upstreams[agent.Upstream].Env)
	on := false
	for _, layer := range layers {
		if value, set := toolContextValue(layer); set {
			on = value == "1"
		}
	}
	return on
}

func toolContextValue(env map[string]string) (value string, set bool) {
	value, set = env[runtime.ToolContextEnv]
	return processenv.ExpandSessionEnvValue(value), set
}
