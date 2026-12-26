package reviewer

import "path/filepath"

// DispatchEnvironment projects the selected native agent's existing credential
// layout into an isolated Agent Layer invocation. Credential values are passed
// only in the child environment, never in arguments or logs.
func (c Config) DispatchEnvironment(provider, home, auth, work string) ([]EnvAssignment, error) {
	env := []EnvAssignment{{Name: "HOME", Value: home}}
	switch provider {
	case Codex:
		env = append(env, EnvAssignment{Name: "CODEX_HOME", Value: auth}, EnvAssignment{Name: "CODEX_DISABLE_AUTO_UPDATE", Value: "1"})
	case Claude:
		env = append(env, EnvAssignment{Name: "CLAUDE_CONFIG_DIR", Value: auth}, EnvAssignment{Name: "DISABLE_AUTOUPDATER", Value: "1"}, EnvAssignment{Name: "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", Value: "1"})
		if c.ClaudeOAuthToken != "" {
			env = append(env, EnvAssignment{Name: "CLAUDE_CODE_OAUTH_TOKEN", Value: c.ClaudeOAuthToken})
		}
	case Grok:
		durable, err := c.resolvedAuth(provider)
		if err != nil {
			return nil, err
		}
		// Grok replaces its credentials atomically in the shared directory.
		env = append(env,
			EnvAssignment{Name: "GROK_HOME", Value: auth},
			EnvAssignment{Name: "GROK_AUTH_PATH", Value: filepath.Join(durable, "auth.json")},
			EnvAssignment{Name: "GROK_DISABLE_API_KEY_AUTH", Value: "true"},
			EnvAssignment{Name: "GROK_DISABLE_AUTOUPDATER", Value: "true"},
			EnvAssignment{Name: "GROK_FOLDER_TRUST", Value: "1"},
			EnvAssignment{Name: "GROK_OFFICIAL_MARKETPLACE_AUTO_REGISTER", Value: "0"},
			EnvAssignment{Name: "GROK_MEMORY", Value: "0"})
	case Antigravity:
		appData, err := projectAntigravityHome(projectedRuntime{Home: home, Auth: auth, Work: work}, c.Credential)
		if err != nil {
			return nil, err
		}
		env = append(env, EnvAssignment{Name: "JETSKI_APP_DATA_DIR", Value: appData}, EnvAssignment{Name: "AGY_CLI_DISABLE_AUTO_UPDATE", Value: "true"}, EnvAssignment{Name: "TERM", Value: "dumb"}, EnvAssignment{Name: "NO_COLOR", Value: "1"})
	case Muse:
		durable, err := c.resolvedAuth(provider)
		if err != nil {
			return nil, err
		}
		if err := requireMuseSubscription(durable); err != nil {
			return nil, err
		}
		env = MuseEnvironment(home, auth)
	default:
		return nil, classified(provider, "dispatch", InvalidRequest, "unsupported dispatch agent")
	}
	return env, nil
}
