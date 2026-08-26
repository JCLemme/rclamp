package radio

import "strings"

// ParseRate maps a symbolic rate name (as used in radios.json and radioctl
// --rate) to its wifi_phy_rate_t code. The typed enum stays compile-time in
// the driver (§10 of the RFC); this is the only string bridge.
func ParseRate(s string) (Rate, bool) {
	switch strings.ToLower(s) {
	case "1m":
		return Rate1M, true
	case "2m":
		return Rate2M, true
	case "5.5m":
		return Rate5M5, true
	case "11m":
		return Rate11M, true
	case "6m":
		return Rate6M, true
	case "12m":
		return Rate12M, true
	case "24m":
		return Rate24M, true
	case "54m":
		return Rate54M, true
	default:
		return 0, false
	}
}
