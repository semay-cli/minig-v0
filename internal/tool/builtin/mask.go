package builtin

import (
	"net/netip"
	"regexp"
	"strings"
	"unicode"
)

// Masking for text that comes from logs, traces, and repositories. It works
// on patterns, so it lowers the risk of showing a secret; it cannot rule it
// out. It must not hide what explains a failure: "invalid token: signature
// mismatch" and "token := parse(r)" stay readable.

const masked = "[masked]"

var (
	privateKeyBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|\z)`)
	jwtValue        = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]*)?`)
	authValue       = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)([A-Za-z0-9._~+/=-]{8,})`)
	knownToken      = regexp.MustCompile(`\b(?:gl[a-z]{2,5}-[A-Za-z0-9_.-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|glsa_[A-Za-z0-9_]{20,}|glc_[A-Za-z0-9+/=]{20,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|sk-[A-Za-z0-9_-]{20,})`)
	urlPassword     = regexp.MustCompile(`(://[^/\s:@"']+:)[^@\s/"']+@`)
	cookieValue     = regexp.MustCompile(`(?i)((?:set-)?cookie\\?["']?\s*[:=]\s*)(\\?"(?:[^"\\]|\\[^"])*\\?"|[^"'\r\n]+)`)
	oauthParam      = regexp.MustCompile(`(?i)([?&](?:code|state|nonce|ticket|samlresponse|[a-z_]*token|[a-z_]*secret|password|sig|signature)=)[^&\s"'<>]+`)
	secretPair      = regexp.MustCompile(`(?i)([\w.-]*(?:passw(?:or)?d|passphrase|pwd|secret|token|api[_-]?key|private[_-]?key|access[_-]?key|credential|session[_-]?id|jsessionid|phpsessid|sid|otp|authorization)[\w.-]*)(\\?["']?\s*(?::=|=>|[:=])\s*)(\\?"(?:[^"\\]|\\[^"])*\\?"|'[^']*'|[^\s,;&}\])"']+)`)
	// settingName ends a name that describes a secret instead of holding one.
	settingName    = regexp.MustCompile(`(?i)(?:ttl|expir\w*|lifetime|max_?age|timeout|type|alg(?:orithm)?|enabled|required|issuer|audience|_?name|_?url|_?uri|length|valid|error|status|count)$`)
	passwordName   = regexp.MustCompile(`(?i)passw(?:or)?d|passphrase|pwd|otp`)
	settingLiteral = regexp.MustCompile(`(?i)^(?:true|false|null|none|nil|undefined|missing|empty|expired|invalid|revoked)$`)

	emailValue  = regexp.MustCompile(`\b([A-Za-z0-9])[A-Za-z0-9._%+\\-]*@((?:[A-Za-z0-9-]+\\*\.)+[A-Za-z]{2,})\b`) // a LogQL query escapes its dots
	phoneValue  = regexp.MustCompile(`\+\d[\d ()-]{7,16}\d`)
	cardValue   = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	ipv4Value   = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	ipv6Value   = regexp.MustCompile(`(?i)[0-9a-f]{0,4}(?::[0-9a-f]{0,4}){2,7}`) // netip decides what is an address
	personField = regexp.MustCompile(`(?i)(\b(?:(?:first|middle|last|full|given|family|display|father|mother|maiden)_?name|(?:phone|mobile|msisdn|telephone|street|birth|dob|national_?id|passport_?(?:no|num|id)|ssn|tax_?id|(?:home|postal|mailing)_?address|address_?line)\w*)\\?["']?\s*[:=]\s*)(\\?"(?:[^"\\]|\\[^"])*\\?"|[^\s,;&}"']+)`)

	// secretPath names files whose purpose is to hold secrets.
	secretPath  = regexp.MustCompile(`(?i)(?:^|/)(?:\.env(?:\.[\w-]+)*|\.npmrc|\.pypirc|\.netrc|\.pgpass|\.htpasswd|id_(?:rsa|dsa|ecdsa|ed25519)|credentials(?:\.\w+)?|secrets?\.(?:ya?ml|json|toml|env|properties|ini))$|\.(?:pem|key|p12|pfx|jks|keystore|kdbx|tfstate)$`)
	examplePath = regexp.MustCompile(`(?i)\.(?:example|sample|template|dist)$`)
)

// MaskSecrets hides credentials in logs, traces, and settings files.
func MaskSecrets(text string) string { return maskSecrets(text, false) }

// MaskCodeSecrets hides credentials in source code. Only literals are
// hidden, so the code that handles tokens can still be read.
func MaskCodeSecrets(text string) string { return maskSecrets(text, true) }

func maskSecrets(text string, code bool) string {
	text = privateKeyBlock.ReplaceAllString(text, masked)
	text = jwtValue.ReplaceAllString(text, masked)
	text = knownToken.ReplaceAllString(text, masked)
	text = urlPassword.ReplaceAllString(text, "${1}"+masked+"@")
	text = oauthParam.ReplaceAllString(text, "${1}"+masked)
	text = replaceGroups(authValue, text, func(g []string) string {
		if !looksRandom(g[3]) {
			return g[0] // "Basic authentication", "bearer validation"
		}
		return g[1] + g[2] + masked
	})
	if !code {
		text = cookieValue.ReplaceAllStringFunc(text, func(m string) string {
			g := cookieValue.FindStringSubmatch(m)
			if !strings.Contains(g[2], "=") && !looksRandom(g[2]) {
				return m // "cookie: missing"
			}
			return g[1] + masked
		})
	}
	return replaceGroups(secretPair, text, func(g []string) string {
		name, value := g[1], strings.Trim(g[3], `\"'`)
		quoted := strings.ContainsAny(g[3][:1], `\"'`)
		switch {
		case value == "" || strings.HasPrefix(value, "[masked") || settingName.MatchString(name) || settingLiteral.MatchString(value):
			return g[0]
		case code && !quoted:
			return g[0] // an expression, not a literal
		case code && (strings.HasPrefix(value, "$") || strings.HasPrefix(value, "{")):
			return g[0] // a reference to a variable
		case !passwordName.MatchString(name) && !looksRandom(value):
			return g[0] // words, such as "token: signature mismatch"
		}
		return g[1] + g[2] + masked
	})
}

// looksRandom tells a credential from ordinary words.
func looksRandom(s string) bool {
	if strings.ContainsRune(strings.TrimSpace(s), ' ') {
		return false
	}
	digits := strings.ContainsFunc(s, unicode.IsDigit)
	return len(s) >= 24 || (len(s) >= 6 && digits) || strings.ContainsAny(s, "=+/") && len(s) >= 8
}

func replaceGroups(re *regexp.Regexp, text string, f func([]string) string) string {
	var b strings.Builder
	last := 0
	for _, at := range re.FindAllStringSubmatchIndex(text, -1) {
		g := make([]string, len(at)/2)
		for i := range g {
			if at[2*i] >= 0 {
				g[i] = text[at[2*i]:at[2*i+1]]
			}
		}
		b.WriteString(text[last:at[0]])
		b.WriteString(f(g))
		last = at[1]
	}
	b.WriteString(text[last:])
	return b.String()
}

// MaskPII hides personal data in text that is shown to the user or saved:
// email addresses, phone and card numbers, names, and public IP addresses.
// Private addresses stay, because they identify services.
func MaskPII(text string) string {
	text = personField.ReplaceAllString(text, "${1}"+masked)
	text = maskEmails(text)
	text = phoneValue.ReplaceAllString(text, masked)
	text = cardValue.ReplaceAllStringFunc(text, func(m string) string {
		if luhn(m) {
			return masked
		}
		return m // an id or a timestamp
	})
	hidePublic := func(m string) string {
		addr, err := netip.ParseAddr(m)
		if err != nil || !addr.IsGlobalUnicast() || addr.IsPrivate() {
			return m
		}
		return "[masked-ip]"
	}
	text = ipv4Value.ReplaceAllStringFunc(text, hidePublic)
	return ipv6Value.ReplaceAllStringFunc(text, hidePublic)
}

// maskEmails hides only email addresses. Source code has fields such as
// first_name, and masking what follows them would hide the code.
func maskEmails(text string) string {
	return emailValue.ReplaceAllString(text, "${1}***@${2}")
}

func luhn(s string) bool {
	sum, n := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		d := int(s[i] - '0')
		if n%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		n++
	}
	return n >= 13 && sum%10 == 0
}

// holdsSecrets is true for a file that exists to hold secrets. An example
// file is not one.
func holdsSecrets(path string) bool {
	return secretPath.MatchString(path) && !examplePath.MatchString(path)
}
