package main

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"arclamp/internal/auth"
)

// runToken implements the `arclamp token` subcommands (§3.2):
//
//	mint <tag> [--expires 7d]
//	list
//	revoke <name>
func runToken(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: arclamp token <mint|list|revoke> [...]")
	}
	switch args[0] {
	case "mint":
		return tokenMint(args[1:])
	case "list":
		return tokenList(args[1:])
	case "revoke":
		return tokenRevoke(args[1:])
	default:
		return fmt.Errorf("unknown token subcommand %q", args[0])
	}
}

func tokenMint(args []string) error {
	fs := flag.NewFlagSet("mint", flag.ExitOnError)
	tokensPath := fs.String("tokens", "service_tokens.json", "token registry path")
	expires := fs.String("expires", "", "expiry like 7d, 1h, 90m")
	if err := fs.Parse(args); err != nil {
		return err
	}
	tag := fs.Arg(0)
	if tag == "" {
		return fmt.Errorf("mint requires a tag: arclamp token mint <tag>")
	}
	var exp time.Duration
	if *expires != "" {
		d, err := parseDuration(*expires)
		if err != nil {
			return err
		}
		exp = d
	}
	token, err := auth.Mint(*tokensPath, tag, exp)
	if err != nil {
		return err
	}
	fmt.Printf("token %q minted (shown once):\n%s\n", tag, token)
	return nil
}

func tokenList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	tokensPath := fs.String("tokens", "service_tokens.json", "token registry path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	entries, err := auth.List(*tokensPath)
	if err != nil {
		return err
	}
	for _, e := range entries {
		exp := "never"
		if e.ExpiresAt != nil {
			exp = e.ExpiresAt.UTC().Format(time.RFC3339)
		}
		fmt.Printf("%-20s sha256=%s expires=%s\n", e.Name, e.SHA256[:16], exp)
	}
	return nil
}

func tokenRevoke(args []string) error {
	fs := flag.NewFlagSet("revoke", flag.ExitOnError)
	tokensPath := fs.String("tokens", "service_tokens.json", "token registry path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name := fs.Arg(0)
	if name == "" {
		return fmt.Errorf("revoke requires a token name")
	}
	if err := auth.Revoke(*tokensPath, name); err != nil {
		return err
	}
	fmt.Printf("revoked %q (SIGHUP the server to apply)\n", name)
	return nil
}

// parseDuration accepts compact durations like 7d, 30d, 1h, 90m.
func parseDuration(s string) (time.Duration, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	switch {
	case strings.HasSuffix(s, "d"):
		return parseIntDur(strings.TrimSuffix(s, "d"), 24*time.Hour)
	case strings.HasSuffix(s, "h"):
		return parseIntDur(strings.TrimSuffix(s, "h"), time.Hour)
	case strings.HasSuffix(s, "m"):
		return parseIntDur(strings.TrimSuffix(s, "m"), time.Minute)
	default:
		return time.ParseDuration(s)
	}
}

func parseIntDur(s string, unit time.Duration) (time.Duration, error) {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, fmt.Errorf("bad duration %q", s)
	}
	return time.Duration(n) * unit, nil
}
