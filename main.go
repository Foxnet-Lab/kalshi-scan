package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"google.golang.org/genai"
)

// ---------- model registry (verified against live AI Studio API) ----------

// FreeTierQuota mirrors the published free-tier per-model limits
// (requests/min, tokens/min, requests/day). The harness routes calls through
// QuotaGate so we never trip a 429.
type FreeTierQuota struct {
	Model    string `json:"model"`
	Role     string `json:"role"` // researcher | communicator | embedder | verifier
	RPM      int    `json:"rpm"`
	TPM      int64  `json:"tpm"`
	RPD      int    `json:"rpd"`
	MaxInput int    `json:"max_input_tokens"`
}

var models = []FreeTierQuota{
	{Model: "gemini-3.1-flash-lite", Role: "researcher", RPM: 15, TPM: 250_000, RPD: 500, MaxInput: 1_048_576},
	{Model: "gemini-3.5-flash-lite", Role: "researcher", RPM: 15, TPM: 250_000, RPD: 500, MaxInput: 1_048_576},
	{Model: "gemma-4-26b-a4b-it", Role: "communicator", RPM: 30, TPM: 16_000, RPD: 14_400, MaxInput: 16_384},
	{Model: "gemma-4-31b-it", Role: "communicator", RPM: 30, TPM: 16_000, RPD: 14_400, MaxInput: 16_384},
	{Model: "gemini-embedding-2", Role: "embedder", RPM: 100, TPM: 30_000, RPD: 1_000, MaxInput: 8_192},
	{Model: "gemini-decision-1", Role: "verifier", RPM: 200, TPM: 50_000, RPD: 10_000, MaxInput: 262_144},
}

// quotaFor returns the free-tier budget for a model ID.
func quotaFor(model string) *FreeTierQuota {
	for i := range models {
		if models[i].Model == model {
			return &models[i]
		}
	}
	return nil
}

// rowsFor returns registrations filtered by role (empty role = all).
func rowsFor(role string) []FreeTierQuota {
	var out []FreeTierQuota
	for _, q := range models {
		if role == "" || q.Role == role {
			out = append(out, q)
		}
	}
	return out
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(os.Args) < 2 {
		usage()
		return nil
	}

	key := os.Getenv("GEMINI_API_KEY")
	if key == "" && strings.ToLower(os.Args[1]) != "status" && strings.ToLower(os.Args[1]) != "roles" {
		return fmt.Errorf("GEMINI_API_KEY is not set (see .env.example)")
	}

	// All modes build the client through the shared constructor. status/roles
	// do not need the AI client, so allow nil there.
	var client *genai.Client
	var err error
	switch strings.ToLower(os.Args[1]) {
	case "verify", "check", "research", "verify-space":
		client, err = genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:  key,
			Backend: genai.BackendGeminiAPI,
		})
		if err != nil {
			return fmt.Errorf("genai client: %w", err)
		}
	}

	switch strings.ToLower(os.Args[1]) {
	case "verify":
		if len(os.Args) < 3 {
			return fmt.Errorf("usage: kalshi-gemini verify <question> [input...]")
		}
		return cmdVerify(ctx, os.Args[2], os.Args[3:])
	case "verify-space":
		n := 10
		if len(os.Args) >= 3 {
			fmt.Sscanf(os.Args[2], "%d", &n)
		}
		if n <= 0 {
			n = 10
		}
		return cmdVerifySpace(ctx, n, defaultDataFile("gemini_verdicts.json"))
	case "research":
		dryRun := containsFlag(os.Args[2:], "--dry-run")
		skipEmbed := containsFlag(os.Args[2:], "--no-embed")
		args := withoutFlags(os.Args[2:])
		if len(args) < 1 {
			return fmt.Errorf("usage: kalshi-gemini research <topic> [--dry-run] [--no-embed]")
		}
		prompt := joinArgs(args)
		return runResearch(ctx, client, prompt, researchOpts{dryRun: dryRun, skipEmbed: skipEmbed})
	case "check":
		return cmdCheck(ctx, client)
	case "status":
		return cmdOpenCodeStatus()
	case "roles":
		fmt.Println("model registry:")
		for _, q := range models {
			fmt.Printf("  %-28s %-14s rpd=%d rpm=%d tpm=%d\n", q.Model, q.Role, q.RPD, q.RPM, q.TPM)
		}
		return nil
	default:
		usage()
		return fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
}

func usage() {
	fmt.Println(`kalshi-gemini - Gemini researcher/verifier harness over opencode

USAGE
  kalshi-gemini <subcommand> [args]

SUBCOMMANDS
  verify <question> [input...]  ask Gemini Decision 1 to decide on a question
  verify-space [n]              verify the scanner's ACTIVE signals with Decision 1
  research <topic> [--dry-run]  run researchers -> communicators -> embed -> verify
  check                         smoke-test every model in the registry
  status                        probe the opencode service the harness drives
  roles                         print the model registry + free-tier quotas

CONFIG
  GEMINI_API_KEY          AI Studio key (required)
  OPENCODE_SERVICE_URL    opencode service endpoint (default http://127.0.0.1:49374)`)
}

// ---------- tiny arg helpers ----------

func containsFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

func withoutFlags(args []string) []string {
	var out []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func joinArgs(args []string) string { return strings.Join(args, " ") }
