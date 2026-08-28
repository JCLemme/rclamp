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
//	mint <name> [--expires 7d] [--perms control,mint] [--tags prod,dashboard]
//	list
//	revoke <id>
//
// These operate directly on the registry with the signing key (bootstrap and
// disaster recovery). Ongoing minting goes through the API (POST /v1/tokens),
// which records minted_by for cascade revocation.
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
	tokenKey := fs.String("token-key", "token.key", "token registry signing key")
	expires := fs.String("expires", "", "expiry like 7d, 1h, 90m")
	perms := fs.String("perms", "", "comma-separated permissions (empty = full access)")
	tags := fs.String("tags", "", "comma-separated tags")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name := fs.Arg(0)
	if name == "" {
		return fmt.Errorf("mint requires a name: arclamp token mint <name>")
	}
	var exp time.Duration
	if *expires != "" {
		if strings.HasPrefix(strings.TrimSpace(*expires), "-") {
			return fmt.Errorf("negative expiry is not allowed (would mint a never-expiring token)")
		}
		d, err := parseDuration(*expires)
		if err != nil {
			return err
		}
		exp = d
	}
	store, err := auth.NewTokenStore(*tokensPath, *tokenKey)
	if err != nil {
		return err
	}
	var permList, tagList []string
	if *perms != "" {
		for _, p := range strings.Split(*perms, ",") {
			if p = strings.TrimSpace(p); p != "" {
				permList = append(permList, p)
			}
		}
	}
	if *tags != "" {
		for _, t := range strings.Split(*tags, ",") {
			if t = strings.TrimSpace(t); t != "" {
				tagList = append(tagList, t)
			}
		}
	}
	token, entry, err := store.Mint(name, exp, permList, tagList, "")
	if err != nil {
		return err
	}
	fmt.Printf("token %q minted (shown once):\n%s\nid: %s\n", name, token, entry.ID)
	return nil
}

func tokenList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	tokensPath := fs.String("tokens", "service_tokens.json", "token registry path")
	tokenKey := fs.String("token-key", "token.key", "token registry signing key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := auth.NewTokenStore(*tokensPath, *tokenKey)
	if err != nil {
		return err
	}
	for _, e := range store.EntriesList() {
		exp := "never"
		if e.ExpiresAt != nil {
			exp = e.ExpiresAt.UTC().Format(time.RFC3339)
		}
		state := "live"
		if e.RevokedAt != nil {
			state = "revoked " + e.RevokedAt.UTC().Format(time.RFC3339)
		}
		perm := "full"
		if len(e.Permissions) > 0 {
			perm = strings.Join(e.Permissions, ",")
		}
		fmt.Printf("%-24s id=%-12s perms=%-16s minted_by=%-12s expires=%s %s\n",
			e.Name, e.ID, perm, e.MintedBy, exp, state)
	}
	return nil
}

func tokenRevoke(args []string) error {
	fs := flag.NewFlagSet("revoke", flag.ExitOnError)
	tokensPath := fs.String("tokens", "service_tokens.json", "token registry path")
	tokenKey := fs.String("token-key", "token.key", "token registry signing key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	id := fs.Arg(0)
	if id == "" {
		return fmt.Errorf("revoke requires a token id (arclamp token list)")
	}
	store, err := auth.NewTokenStore(*tokensPath, *tokenKey)
	if err != nil {
		return err
	}
	revoked, err := store.Revoke(auth.TokenID(id))
	if err != nil {
		return err
	}
	fmt.Printf("revoked %s + %d descendant(s) (SIGHUP not needed; the server picks it up if it re-reads)\n", id, len(revoked)-1)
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
