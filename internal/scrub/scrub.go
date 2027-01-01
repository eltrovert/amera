// Package scrub removes secrets from text before it is stored.
package scrub

import (
	"regexp"
	"strings"
)

const redacted = "[redacted]"

// A rule replaces the first matching capture group, or the whole match when it has none.
type rule struct {
	name string
	// Lowercase literals, one of which must be present. Running the regexp only then keeps
	// large inputs cheap.
	hints []string
	re    *regexp.Regexp
	ok    func(match, secret string) bool
}

func r(name, pattern string, ok func(match, secret string) bool, hints ...string) rule {
	return rule{name, hints, regexp.MustCompile(pattern), ok}
}

const (
	pemBegin = `-----BEGIN[A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
	pemEnd   = `-----END[A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
	// What may follow "Bearer " or "Basic ".
	credential = `[A-Za-z0-9._~+/=-]`

	secretWord = `(?:password|passwd|passphrase|pwd|secret|token|api[ _-]?key|(?:access|private|auth|client|encryption|enc|master|signing|proxy|llm)[_-]?key|[_-]pass|credentials?)`
	// The name has to end in the secret word, so token_count, password_hash and secretName do not count.
	keyName = `([A-Za-z0-9_.-]*` + secretWord + `(?:[_-]?(?:key|value|base|b64|base64|prod|dev|staging|test|[0-9]+))*)`
)

// Order matters: the specific formats run before key=value, which would otherwise claim them.
// ponytail: curl -u user:pass and tokens with no prefix and no name pass through; add a rule
// when one shows up.
var rules = []rule{
	// The body needs a long base64 run, so prose naming both markers survives.
	r("private_key", pemBegin+`[\s\S]*?[A-Za-z0-9+/]{32}[\s\S]*?`+pemEnd, nil, "-----end"),
	// A block cut off before its END line.
	r("private_key", pemBegin+`(?:(?:\\r|\\n|\s)*[A-Za-z0-9+/=]{32,})+`, nil, "-----begin"),
	r("jwt", `\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*(?:\.[A-Za-z0-9_-]+){0,2}`, nil, "eyj"),
	r("cloudflare", `\beyJhIjoi[A-Za-z0-9+/=_-]{40,}`, nil, "eyjhijoi"),
	r("auth_header", `(?i)authorization\\?["'\x60]?[ \t]*[:=,][ \t]*\\?["'\x60]?(?:bearer|basic|token)[ \t]+(`+credential+`{8,})`,
		func(_, s string) bool { return !placeholder(s) }, "authorization"),
	r("auth_header", `\b(?:[Bb]earer|BEARER|Basic)[ \t]+(`+credential+`{16,})`,
		func(_, s string) bool { return randomLooking(s) }, "bearer", "basic"),
	r("url_password", `[A-Za-z][A-Za-z0-9+.-]*://[^\s/:@"'\x60<>]*:([^\s/?#"'\x60<>]+)@`,
		func(_, s string) bool { return !placeholder(s) }, "://"),

	r("aws", `\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`, nil, "akia", "asia"),
	r("google", `\bAIza[0-9A-Za-z_-]{30,}`, nil, "aiza"),
	r("google", `\bya29\.[0-9A-Za-z_-]{20,}`, nil, "ya29."),
	r("google", `\bGOCSPX-[0-9A-Za-z_-]{20,}`, nil, "gocspx-"),
	r("github", `\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{30,})`, nil, "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"),
	r("gitlab", `\bgl(?:pat|ptt|dt|rt|cbt|oas|soat|ft|imt|agent)-[A-Za-z0-9_-]{20,}(?:\.[a-z0-9]{2}\.[a-z0-9]{9})?`, nil, "glpat-", "glptt-", "gldt-", "glrt-", "glcbt-", "gloas-", "glsoat-", "glft-", "glimt-", "glagent-"),
	r("slack", `\b(?:xox[abposr]|xapp)-[A-Za-z0-9-]{10,}`, nil, "xox", "xapp-"),
	r("slack", `hooks\.slack\.com/services/([A-Za-z0-9/_+-]{20,})`, nil, "hooks.slack.com"),
	r("sk_key", `\bsk-[A-Za-z0-9_-]{20,}`, func(_, s string) bool { return strings.ContainsAny(s, "0123456789") }, "sk-"),
	r("stripe", `\b(?:(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|whsec_[A-Za-z0-9+/=]{20,})`, nil, "sk_", "rk_", "whsec_"),
	r("tailscale", `\btskey-[A-Za-z0-9-]{10,}`, nil, "tskey-"),
	r("cloudflare", `\b(?:cf(?:k|ut|at)_[A-Za-z0-9]{30,}|v1\.0-[a-f0-9]{24}-[a-f0-9]{100,})`, nil, "cfk_", "cfut_", "cfat_", "v1.0-"),
	r("npm", `\bnpm_[A-Za-z0-9]{30,}`, nil, "npm_"),
	r("huggingface", `\bhf_[A-Za-z0-9]{30,}`, nil, "hf_"),
	r("telegram", `(?:\b|bot)([0-9]{6,12}:AA[A-Za-z0-9_-]{30,})`, nil, ":aa"),
	r("linear", `\blin_(?:api|oauth|wh)_[A-Za-z0-9]{30,}`, nil, "lin_"),
	r("supabase", `\b(?:sbp|sb_secret)_[A-Za-z0-9_-]{20,}`, nil, "sbp_", "sb_secret_"),
	r("postman", `\bPM(?:AK|AT)-[A-Za-z0-9-]{20,}`, nil, "pmak-", "pmat-"),

	r("cli_flag", `(?:--(?:password|token|secret|api-key)[ \t]+|\bsshpass[ \t]+-p[ \t]*)["']?([^\s"'\x60,;&<>\\-][^\s"'\x60,;&<>\\]{5,})`,
		func(_, s string) bool { return randomLooking(s) && !strings.HasPrefix(s, "id=") }, "--password", "--token", "--secret", "--api-key", "sshpass"),

	// A secret word followed by the value itself, as in "reset the db pass to Tr0ub4dor" or
	// "use this installer token X...". Only a value with a digit, or one of 16 characters or
	// more, counts, so "reset my password to the old one" and "the token expired" stay as they are.
	r("named_value", `(?i)\b(?:password|passwd|passphrase|pwd|secret|token|api[ _-]?key|(?:access|private|auth)[_-]?key|pass|key)(?:[ \t]+(?:to|into|as|is))?[ \t]+["'\x60]?([A-Za-z0-9._~+/=-]+)`,
		credentialValue, "password", "passwd", "passphrase", "secret", "token", "key", "pass", "credential"),
	// The value may sit in plain, single, backtick or JSON-escaped quotes, or none.
	r("key_value", `(?i)`+keyName+`(?:\\?["'\x60])?[ \t]*(?:=>|:=|=|:)[ \t]*`+
		`(?:\\"([^"\\\n]+)\\"|"((?:[^"\\\n]|\\.)+)"|'([^'\n]+)'|\x60([^\x60\n]+)\x60|([^\s"'\x60,;&<>\\]*[^\s"'\x60,;&<>\\.:)\]}]))`,
		keyValue, "password", "passwd", "passphrase", "pwd", "secret", "token", "key", "pass", "credential"),
}

// Text returns s with every secret replaced by [redacted].
func Text(s string) string { return Redact(s, nil) }

// Redact is Text that also adds the number of replacements made by each rule to counts.
func Redact(s string, counts map[string]int) string {
	lower := strings.ToLower(s)
	for _, ru := range rules {
		if !containsAny(lower, ru.hints) {
			continue
		}
		var b strings.Builder
		last := 0
		for _, m := range ru.re.FindAllStringSubmatchIndex(s, -1) {
			from, to := span(m)
			if ru.ok != nil && !ru.ok(s[m[0]:m[1]], s[from:to]) {
				continue
			}
			b.WriteString(s[last:from])
			b.WriteString(redacted)
			last = to
			if counts != nil {
				counts[ru.name]++
			}
		}
		if last > 0 {
			b.WriteString(s[last:])
			s = b.String()
		}
	}
	return s
}

// span is the part of a match to replace. In key_value the first group is the key name,
// which stays, so the last participating group is the one that counts.
func span(m []int) (int, int) {
	for i := len(m) - 2; i >= 2; i -= 2 {
		if m[i] >= 0 {
			return m[i], m[i+1]
		}
	}
	return m[0], m[1]
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

var (
	placeholderWord = regexp.MustCompile(`(?i)^(?:true|false|null|nil|none|undefined|empty|required|optional|string|str|number|bool|boolean|redacted|hidden|changeme|example|placeholder|password|passwd|secret|token|bearer|basic|x+|\.+|\*+|-+|your[_-].*|my[_-](?:password|secret|token|api[_-]?key))$`)
	// $VAR, ${VAR}, $(cmd), ${{ x }}, <x>, {x}, [redacted], %s, ****, and code such as f(x) or env["X"].
	reference = regexp.MustCompile(`^(?:\$[A-Za-z_({]|\$$|[<{\[%*]|[A-Za-z_][A-Za-z0-9_.]*[(\[])|\{\{|\$\{`)
	dotted    = regexp.MustCompile(`^[A-Za-z_]{1,40}(?:\.[A-Za-z_][A-Za-z0-9_]{0,40})+$`)
	envName   = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)
	path      = regexp.MustCompile(`^(?:\.{0,2}/|~/)|^[a-z0-9_.-]+(?:/[a-z0-9_.-]+)+$|\.(?:go|py|ts|js|json|ya?ml|toml|env|txt|md|pem|key|conf|sh)$`)
)

func placeholder(v string) bool {
	return placeholderWord.MatchString(v) || reference.MatchString(v)
}

// credentialValue is for a value that follows a secret word with no punctuation, where there is
// less to go on. A word of plain letters is not one, whatever its case.
func credentialValue(_, v string) bool {
	if placeholder(v) || dotted.MatchString(v) || path.MatchString(v) || envName.MatchString(v) {
		return false
	}
	// Counted from the end, because a sentence's full stop may be part of the match.
	n := 0
	for range v {
		n++
	}
	if n >= 16 {
		return true
	}
	return strings.ContainsAny(v, "0123456789")
}

// randomLooking separates a credential from a word or an identifier.
func randomLooking(v string) bool {
	if placeholder(v) || dotted.MatchString(v) || path.MatchString(v) {
		return false
	}
	var lower, upper, digit, symbol bool
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		case c != '-' && c != '_' && c != '.':
			symbol = true
		}
	}
	return digit || symbol || lower && upper && len(v) >= 16
}

func keyValue(match, v string) bool {
	switch {
	case len(v) < 4, placeholder(v), envName.MatchString(v), path.MatchString(v),
		strings.ContainsAny(v, " \t"), strings.Contains(v, "://"), strings.HasPrefix(v, "sha256:"):
		return false
	}
	if last := match[len(match)-1]; last == '"' || last == '\'' || last == '`' {
		return !strings.HasPrefix(strings.ToLower(match), strings.ToLower(v))
	}
	if len(v) < 6 {
		return false
	}
	// NAME=value in an env file holds a literal, even one made of plain words.
	if name, _, found := strings.Cut(match, "="); found && envName.MatchString(strings.TrimPrefix(name, "export ")) {
		return !dotted.MatchString(v)
	}
	return randomLooking(v)
}
