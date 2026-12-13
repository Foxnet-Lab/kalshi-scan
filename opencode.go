package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// ---------- opencode service client (the harness's agent plumbing) ----------

// openCodeInfo is a subset of opencode's /api/info response.
type openCodeInfo struct {
	Version      string         `json:"version"`
	PID          int            `json:"pid"`
	Hostname     string         `json:"hostname"`
	URLs         []string       `json:"urls"`
	Capabilities map[string]any `json:"capabilities"`
}

// openCodeService bundles endpoint + basic-auth credentials so the harness can
// drive the opencode service. It reads ~/.config/opencode/service.json.
type openCodeService struct {
	URL      string
	Username string
	Password string
	hc       *http.Client
}

// servicePassword reads the opencode service password from its config.
func servicePassword() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	// Typical locations: XDG config or ~/.config/opencode.
	for _, p := range []string{
		os.Getenv("XDG_CONFIG_HOME") + "/opencode/service.json",
		filepath.Join(home, ".config/opencode/service.json"),
	} {
		if p == "" {
			continue
		}
		data, err := os.ReadFile(p)
		if err == nil {
			var cfg struct {
				Password string `json:"password"`
			}
			if json.Unmarshal(data, &cfg) == nil && cfg.Password != "" {
				return cfg.Password
			}
		}
	}
	return ""
}

func newOpenCodeService() *openCodeService {
	return &openCodeService{
		URL:      openCodeServiceURL(),
		Username: "opencode",
		Password: servicePassword(),
		hc:       &http.Client{Timeout: 15 * time.Second},
	}
}

func (s *openCodeService) get(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", s.URL+path, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(s.Username, s.Password)
	resp, err := s.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d: %s", resp.StatusCode, clip(string(body)))
	}
	if dst != nil {
		return json.Unmarshal(body, dst)
	}
	return nil
}

// cmdOpenCodeStatus probes the opencode service the harness drives.
func cmdOpenCodeStatus() error {
	s := newOpenCodeService()
	if s.Password == "" {
		fmt.Fprintln(os.Stderr, "warning: no service password found; auth may fail")
	}
	var info openCodeInfo
	if err := s.get(context.Background(), "/api/info", &info); err != nil {
		return fmt.Errorf("opencode service at %s: %w", s.URL, err)
	}
	fmt.Printf("opencode service: version=%s pid=%d host=%s\n", info.Version, info.PID, info.Hostname)
	for _, u := range info.URLs {
		fmt.Printf("  url: %s\n", u)
	}
	return nil
}
