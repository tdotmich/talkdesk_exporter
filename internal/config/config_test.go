package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()

	configFilePath := filepath.Join(t.TempDir(), "talkdesk_exporter.yaml")

	err := os.WriteFile(configFilePath, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("write config file: %v", err)
	}

	return configFilePath
}

func TestLoad(t *testing.T) {
	t.Setenv("TALKDESK_CLIENT_ID", "id")
	t.Setenv("TALKDESK_CLIENT_SECRET", "secret")

	configFilePath := writeConfigFile(t, `
talkdesk:
  account_name: my-account
  api_base_url: https://api.talkdeskapp.com/
  live_queries:
    - total_arrived_contacts
`)

	cfg, err := Load(configFilePath)
	if err != nil {
		t.Fatalf("Load returned an unexpected error: %v", err)
	}

	if cfg.Talkdesk.BaseAPIURL != "https://api.talkdeskapp.com" {
		t.Errorf("expected the trailing slash to be removed, got %q", cfg.Talkdesk.BaseAPIURL)
	}

	if cfg.Talkdesk.TokenURL != "https://my-account.talkdeskid.com/oauth/token" {
		t.Errorf("unexpected default token URL %q", cfg.Talkdesk.TokenURL)
	}

	if len(cfg.Talkdesk.LiveQueries) != 1 || cfg.Talkdesk.LiveQueries[0].Query != "total_arrived_contacts" || cfg.Talkdesk.LiveQueries[0].Alias != "total_arrived_contacts" {
		t.Errorf("unexpected live_queries: %+v", cfg.Talkdesk.LiveQueries)
	}
}

func TestLoadDerivesRegionalTokenURL(t *testing.T) {
	t.Setenv("TALKDESK_CLIENT_ID", "id")
	t.Setenv("TALKDESK_CLIENT_SECRET", "secret")

	cases := map[string]string{
		"https://api.talkdeskapp.com":   "https://my-account.talkdeskid.com/oauth/token",
		"https://api.talkdeskapp.eu":    "https://my-account.talkdeskid.eu/oauth/token",
		"https://api.talkdeskappca.com": "https://my-account.talkdeskidca.com/oauth/token",
		"https://api.talkdeskapp.co.uk": "https://my-account.talkdeskid.co.uk/oauth/token",
	}

	for apiURL, expectedTokenURL := range cases {
		path := writeConfigFile(t, fmt.Sprintf(`
talkdesk:
  account_name: my-account
  api_base_url: %s
  live_queries:
    - total_arrived_contacts
`, apiURL))

		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("api_base_url=%s: unexpected error: %v", apiURL, err)
		}
		if cfg.Talkdesk.TokenURL != expectedTokenURL {
			t.Errorf("api_base_url=%s: expected token_url %q, got %q", apiURL, expectedTokenURL, cfg.Talkdesk.TokenURL)
		}
	}
}

func TestLoadWithRegionShortcut(t *testing.T) {
	t.Setenv("TALKDESK_CLIENT_ID", "id")
	t.Setenv("TALKDESK_CLIENT_SECRET", "secret")

	path := writeConfigFile(t, `
talkdesk:
  account_name: my-account
  region: uk
  live_queries:
    - total_arrived_contacts
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Talkdesk.BaseAPIURL != "https://api.talkdeskapp.co.uk" {
		t.Errorf("expected UK API URL, got %q", cfg.Talkdesk.BaseAPIURL)
	}
	if cfg.Talkdesk.TokenURL != "https://my-account.talkdeskid.co.uk/oauth/token" {
		t.Errorf("expected UK token URL, got %q", cfg.Talkdesk.TokenURL)
	}
}

func TestLoadStructuredQueriesAndMoreThan16(t *testing.T) {
	t.Setenv("TALKDESK_CLIENT_ID", "id")
	t.Setenv("TALKDESK_CLIENT_SECRET", "secret")

	var lines []string
	lines = append(lines, `
talkdesk:
  account_name: my-account
  region: uk
  live_queries:
    - query: total_arrived_contacts
      alias: support_arrived
      type: counter
      params:
        timespan: today
        timezone: Europe/London
      filters:
        - name: ring_groups
          operator: in
          values: ["support"]
    - query: contacts_in_queue_by_ring_group
      group_label: ring_group`)

	for i := 0; i < 16; i++ {
		lines = append(lines, fmt.Sprintf("    - metric_%d", i))
	}

	path := writeConfigFile(t, strings.Join(lines, "\n"))
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("expected >16 queries to load, got error: %v", err)
	}
	if len(cfg.Talkdesk.LiveQueries) != 18 {
		t.Fatalf("expected 18 queries, got %d", len(cfg.Talkdesk.LiveQueries))
	}

	first := cfg.Talkdesk.LiveQueries[0]
	if first.Alias != "support_arrived" || first.Type != "counter" || first.Params["timespan"] != "today" || len(first.Filters) != 1 {
		t.Errorf("unexpected structured query: %+v", first)
	}

	second := cfg.Talkdesk.LiveQueries[1]
	if second.GroupLabel != "ring_group" || second.Alias != "contacts_in_queue_by_ring_group" {
		t.Errorf("unexpected grouped query: %+v", second)
	}
}

func TestLoadRequiresSecrets(t *testing.T) {
	t.Setenv("TALKDESK_CLIENT_ID", "")
	t.Setenv("TALKDESK_CLIENT_SECRET", "")

	configFilePath := writeConfigFile(t, `
talkdesk:
  account_name: my-account
  api_base_url: https://api.talkdeskapp.com
  live_queries:
    - total_arrived_contacts
`)

	_, err := Load(configFilePath)
	if err == nil {
		t.Fatal("expected an error when TALKDESK_CLIENT_ID is empty")
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	t.Setenv("TALKDESK_CLIENT_ID", "id")
	t.Setenv("TALKDESK_CLIENT_SECRET", "secret")

	// A client secret in the file is an unknown field. It must stay in the environment.
	configFilePath := writeConfigFile(t, `
talkdesk:
  account_name: my-account
  api_base_url: https://api.talkdeskapp.com
  client_secret: do-not-put-me-here
  live_queries:
    - total_arrived_contacts
`)

	_, err := Load(configFilePath)
	if err == nil {
		t.Fatal("expected an error for an unknown field")
	}

	// Unknown field inside a structured live_queries entry must also be rejected.
	nestedPath := writeConfigFile(t, `
talkdesk:
  account_name: my-account
  api_base_url: https://api.talkdeskapp.com
  live_queries:
    - query: total_arrived_contacts
      bogus_field: 123
`)

	if _, err := Load(nestedPath); err == nil {
		t.Fatal("expected an error for an unknown field inside live_queries entry")
	}
}

func TestLoadValidationErrors(t *testing.T) {
	t.Setenv("TALKDESK_CLIENT_ID", "id")
	t.Setenv("TALKDESK_CLIENT_SECRET", "secret")

	cases := map[string]string{
		"unknown region": `
talkdesk:
  account_name: my-account
  region: mars
  live_queries: [total_arrived_contacts]
`,
		"invalid type": `
talkdesk:
  account_name: my-account
  region: uk
  live_queries:
    - query: total_arrived_contacts
      type: histogram
`,
		"counter with group_label": `
talkdesk:
  account_name: my-account
  region: uk
  live_queries:
    - query: contacts_in_queue
      group_label: ring_group
      type: counter
`,
		"duplicate alias": `
talkdesk:
  account_name: my-account
  region: uk
  live_queries:
    - total_arrived_contacts
    - query: contacts_in_queue
      alias: total_arrived_contacts
`,
	}

	for name, content := range cases {
		path := writeConfigFile(t, content)
		if _, err := Load(path); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}
