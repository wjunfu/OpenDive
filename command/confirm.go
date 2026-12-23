package command

import (
	"regexp"
	"strings"
)

type shellRiskRule struct {
	reason string
	re     *regexp.Regexp
}

// High-risk/irreversible shell patterns that require explicit user confirmation.
// NOTE: Pattern matching is a helpful defense-in-depth prompt for obvious
// destructive or credential-access commands; it does NOT claim to stop all
// prompt-injection or obfuscation variants.
var shellRiskRules = []shellRiskRule{
	{
		reason: "recursive or forced file deletion",
		re:     regexp.MustCompile(`(?i)(?:^|[;&|\s])(?:rm\s+-[a-z]*[rf][a-z]*|remove-item\b[^\n]*-(?:recurse|force)\b|ri\b[^\n]*-(?:recurse|force)\b|del\b[^\n]*/[sfq]|erase\b[^\n]*/[sfq]|rmdir\b[^\n]*/s|rd\b[^\n]*/s|clear-recyclebin\b)`),
	},
	{
		reason: "disk, partition, or boot modification",
		re:     regexp.MustCompile(`(?i)(?:^|[;&|\s])(?:format(?:\.com)?\s+[a-z]:|diskpart\b|bcdedit\b|cipher\s+/w|clear-disk\b|format-volume\b)`),
	},
	{
		reason: "system shutdown or restart",
		re:     regexp.MustCompile(`(?i)(?:^|[;&|\s])(?:shutdown(?:\.exe)?\b|stop-computer\b|restart-computer\b)`),
	},
	{
		reason: "Windows registry deletion or modification",
		re:     regexp.MustCompile(`(?i)(?:^|[;&|\s])(?:reg(?:\.exe)?\s+(?:delete|add)\b|remove-item(?:property)?\b[^\n]*(?:hk(?:lm|cu|cr|u|cc):|registry::))`),
	},
	{
		reason: "reading or accessing sensitive credential/key files",
		re:     regexp.MustCompile(`(?i)(?:^|[\s"'/\\])(?:\.env(?:\.[a-z0-9._-]+)?|id_rsa(?:\.pub)?|id_ed25519(?:\.pub)?|\.ssh[/\\]|\.aws[/\\]credentials|secrets\.(?:json|ya?ml)|login data|cookies\.sqlite)(?:$|[\s"'/\\;])`),
	},
}

// NeedsShellConfirmation reports whether a shell script matches an irreversible
// or sensitive operation that must be explicitly confirmed by the user.
func NeedsShellConfirmation(script string) (bool, string) {
	s := strings.TrimSpace(script)
	if s == "" {
		return false, ""
	}
	for _, rule := range shellRiskRules {
		if rule.re.MatchString(s) {
			return true, rule.reason
		}
	}
	return false, ""
}
