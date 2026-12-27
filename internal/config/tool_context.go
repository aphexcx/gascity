package config

import "github.com/gastownhall/gascity/internal/runtime"

// ToolContextOn reports whether the configuration sets [runtime.ToolContextEnv]
// to "1" anywhere that reaches a session's environment. While it does not, the
// city installs no tool hook, leaves no message for one and looks for none.
//
// Only the value as it is written counts. A variable in it has another value in
// each process that would ask.
func (c *City) ToolContextOn() bool {
	if c == nil {
		return false
	}
	on := func(env map[string]string) bool { return env[runtime.ToolContextEnv] == "1" }
	if on(c.Workspace.Env) {
		return true
	}
	for _, provider := range c.Providers {
		if on(provider.Env) {
			return true
		}
	}
	for i := range c.Agents {
		if on(c.Agents[i].Env) {
			return true
		}
	}
	for _, upstream := range c.Upstreams {
		if on(upstream.Env) {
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
		if value, set := layer[runtime.ToolContextEnv]; set {
			on = value == "1"
		}
	}
	return on
}
