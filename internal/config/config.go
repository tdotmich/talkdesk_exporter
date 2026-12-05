package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Talkdesk TalkdeskConfig `yaml:"talkdesk"`
}

type TalkdeskConfig struct {
	AccountName  string            `yaml:"account_name"`
	Region       string            `yaml:"region"`
	BaseAPIURL   string            `yaml:"api_base_url"`
	TokenURL     string            `yaml:"token_url"`
	LiveQueries  []LiveQueryConfig `yaml:"live_queries"`
	ClientID     string            `yaml:"-"`
	ClientSecret string            `yaml:"-"`
}

// LiveQueryConfig describes one Talkdesk Live query to subscribe to.
// In YAML it can be either a plain query name string ("total_arrived_contacts")
// or a mapping with optional alias, params, filters, group_label and type.
type LiveQueryConfig struct {
	Query      string           `yaml:"query"`
	Alias      string           `yaml:"alias"`
	Params     map[string]any   `yaml:"params"`
	Filters    []map[string]any `yaml:"filters"`
	GroupLabel string           `yaml:"group_label"`
	Type       string           `yaml:"type"`
}

// UnmarshalYAML allows each live_queries entry to be a plain string or a mapping.
func (q *LiveQueryConfig) UnmarshalYAML(value *yaml.Node) error {
	// Resolve YAML aliases (*anchor) before inspecting kind.
	if value.Kind == yaml.AliasNode && value.Alias != nil {
		value = value.Alias
	}

	switch value.Kind {
	case yaml.ScalarNode:
		var name string
		if err := value.Decode(&name); err != nil {
			return err
		}
		q.Query = strings.TrimSpace(name)
		q.Alias = q.Query
		return nil

	case yaml.MappingNode:
		type rawQueryConfig struct {
			Query      string           `yaml:"query"`
			Alias      string           `yaml:"alias"`
			Params     map[string]any   `yaml:"params"`
			Filters    []map[string]any `yaml:"filters"`
			GroupLabel string           `yaml:"group_label"`
			Type       string           `yaml:"type"`
		}

		// Reject unknown fields inside structured live_queries items, matching top-level KnownFields(true).
		allowed := map[string]bool{
			"query":       true,
			"alias":       true,
			"params":      true,
			"filters":     true,
			"group_label": true,
			"type":        true,
		}
		for i := 0; i+1 < len(value.Content); i += 2 {
			key := value.Content[i].Value
			if !allowed[key] {
				return fmt.Errorf("line %d: field %q not found in live_queries entry", value.Content[i].Line, key)
			}
		}

		var raw rawQueryConfig
		if err := value.Decode(&raw); err != nil {
			return err
		}

		q.Query = strings.TrimSpace(raw.Query)
		q.Alias = strings.TrimSpace(raw.Alias)
		if q.Alias == "" {
			q.Alias = q.Query
		}
		q.Params = raw.Params
		q.Filters = raw.Filters
		q.GroupLabel = strings.TrimSpace(raw.GroupLabel)
		q.Type = strings.ToLower(strings.TrimSpace(raw.Type))
		return nil

	default:
		return fmt.Errorf("line %d: live_queries entry must be a string or mapping", value.Line)
	}
}

type regionHosts struct {
	apiBaseURL    string
	talkdeskIDDom string
}

var regions = map[string]regionHosts{
	"us": {apiBaseURL: "https://api.talkdeskapp.com", talkdeskIDDom: "talkdeskid.com"},
	"eu": {apiBaseURL: "https://api.talkdeskapp.eu", talkdeskIDDom: "talkdeskid.eu"},
	"ca": {apiBaseURL: "https://api.talkdeskappca.com", talkdeskIDDom: "talkdeskidca.com"},
	"uk": {apiBaseURL: "https://api.talkdeskapp.co.uk", talkdeskIDDom: "talkdeskid.co.uk"},
}

func Load(configFilePath string) (*Config, error) {
	configFile, err := os.Open(configFilePath)
	if err != nil {
		return nil, fmt.Errorf(
			"open config file %q: %w",
			configFilePath,
			err,
		)
	}
	defer configFile.Close()

	var cfg Config

	decoder := yaml.NewDecoder(configFile)
	decoder.KnownFields(true)

	err = decoder.Decode(&cfg)
	if err != nil {
		return nil, fmt.Errorf(
			"decode config file %q: %w",
			configFilePath,
			err,
		)
	}

	// The secrets come from environment variables, so they are never in the config file.
	clientID, exists := os.LookupEnv("TALKDESK_CLIENT_ID")
	if !exists || clientID == "" {
		return nil, fmt.Errorf("TALKDESK_CLIENT_ID is required")
	}

	clientSecret, exists := os.LookupEnv("TALKDESK_CLIENT_SECRET")
	if !exists || clientSecret == "" {
		return nil, fmt.Errorf("TALKDESK_CLIENT_SECRET is required")
	}

	cfg.Talkdesk.ClientID = clientID
	cfg.Talkdesk.ClientSecret = clientSecret

	if cfg.Talkdesk.AccountName == "" {
		return nil, fmt.Errorf("talkdesk.account_name is required")
	}

	regionKey := strings.ToLower(strings.TrimSpace(cfg.Talkdesk.Region))
	if regionKey != "" {
		hosts, ok := regions[regionKey]
		if !ok {
			return nil, fmt.Errorf("unknown talkdesk.region %q (expected us, eu, ca or uk)", cfg.Talkdesk.Region)
		}
		if cfg.Talkdesk.BaseAPIURL == "" {
			cfg.Talkdesk.BaseAPIURL = hosts.apiBaseURL
		}
	}

	if cfg.Talkdesk.BaseAPIURL == "" {
		return nil, fmt.Errorf("talkdesk.api_base_url (or talkdesk.region) is required")
	}

	// Remove a trailing slash so "https://api.example.com/" + "/live-queries" does not become "//live-queries".
	cfg.Talkdesk.BaseAPIURL = strings.TrimRight(cfg.Talkdesk.BaseAPIURL, "/")

	// Derive the regional Talkdesk ID domain automatically when token_url is omitted.
	if cfg.Talkdesk.TokenURL == "" {
		tokenDomain := defaultTokenDomain(regionKey, cfg.Talkdesk.BaseAPIURL)
		cfg.Talkdesk.TokenURL = fmt.Sprintf(
			"https://%s.%s/oauth/token",
			cfg.Talkdesk.AccountName,
			tokenDomain,
		)
	}

	if len(cfg.Talkdesk.LiveQueries) == 0 {
		return nil, fmt.Errorf("at least one talkdesk.live_queries entry is required")
	}

	seenAliases := make(map[string]bool, len(cfg.Talkdesk.LiveQueries))
	for i, q := range cfg.Talkdesk.LiveQueries {
		if q.Query == "" {
			return nil, fmt.Errorf("talkdesk.live_queries[%d]: query name is required", i)
		}
		if q.Alias == "" {
			q.Alias = q.Query
			cfg.Talkdesk.LiveQueries[i].Alias = q.Alias
		}
		if seenAliases[q.Alias] {
			return nil, fmt.Errorf("talkdesk.live_queries[%d]: duplicate query alias %q", i, q.Alias)
		}
		seenAliases[q.Alias] = true

		switch q.Type {
		case "", "gauge", "counter":
		default:
			return nil, fmt.Errorf("talkdesk.live_queries[%d]: invalid type %q (expected gauge or counter)", i, q.Type)
		}

		if q.Type == "counter" && q.GroupLabel != "" {
			return nil, fmt.Errorf("talkdesk.live_queries[%d]: type \"counter\" cannot be combined with group_label", i)
		}
	}

	return &cfg, nil
}

func defaultTokenDomain(regionKey string, baseAPIURL string) string {
	if hosts, ok := regions[regionKey]; ok {
		return hosts.talkdeskIDDom
	}

	parsed, err := url.Parse(baseAPIURL)
	if err == nil {
		host := strings.ToLower(parsed.Hostname())
		switch {
		case strings.HasSuffix(host, ".talkdeskapp.co.uk") || host == "talkdeskapp.co.uk":
			return "talkdeskid.co.uk"
		case strings.HasSuffix(host, ".talkdeskapp.eu") || host == "talkdeskapp.eu":
			return "talkdeskid.eu"
		case strings.HasSuffix(host, ".talkdeskappca.com") || host == "talkdeskappca.com":
			return "talkdeskidca.com"
		}
	}

	return "talkdeskid.com"
}
