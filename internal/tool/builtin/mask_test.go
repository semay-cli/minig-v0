package builtin

import (
	"strings"
	"testing"
)

func TestSecretsAreMaskedAndTheFailureStaysReadable(t *testing.T) {
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.abc_DEF-123"
	for _, in := range []string{
		`Authorization: Bearer S3CRETvalue1234567890`,
		`{"authorization":"Basic dXNlcjpTM0NSRVQxMjM="}`,
		`Cookie: session=S3CRET; theme=dark`,
		`{"msg":"login","headers":{"Set-Cookie":"sid=S3CRET; HttpOnly"}}`,
		`level=warn password=S3CRET user_id=7`,
		`{"password":"S3CRET with spaces"}`,
		`{"body":"{\"password\":\"S3CRET\",\"user\":\"x\"}"}`,
		`refresh_token=S3CRET99aa88bb77`,
		`GET /callback?code=S3CRET&state=S3CRET2 302`,
		`dial postgres://app:S3CRET@db:5432/app`,
		"-----BEGIN RSA PRIVATE KEY-----\nS3CRET\n-----END RSA PRIVATE KEY-----",
		"-----BEGIN PRIVATE KEY-----\nS3CRET cut off here",
		`client_secret: "S3CRET123"`,
	} {
		if out := MaskSecrets(in); strings.Contains(out, "S3CRET") || !strings.Contains(out, masked) {
			t.Errorf("%s\n => %s", in, out)
		}
	}
	if out := MaskSecrets("token " + jwt + " rejected; glpat-abcdefghij1234567890 used"); strings.Contains(out, "eyJ") || strings.Contains(out, "glpat-a") {
		t.Errorf("token formats: %s", out)
	}
	if once := MaskSecrets(`password=S3CRET access_token=S3CRET99aa88bb77 x`); MaskSecrets(once) != once || strings.Contains(once, "]]") {
		t.Errorf("masking twice changes the text: %s => %s", once, MaskSecrets(once))
	}
	for _, in := range []string{
		`invalid token: signature mismatch`,
		`error="token expired" status=401`,
		`token: expired`,
		`session_token_ttl=3600`,
		`Basic authentication failed`,
		`cookie: missing`,
		`trace_id=4bf92f3577b34da6a3ce929d0e0e4736 user_id=42 status=401`,
		`password_expired=true`,
	} {
		if out := MaskSecrets(in); out != in {
			t.Errorf("hidden: %s\n => %s", in, out)
		}
	}
}

func TestCodeThatHandlesTokensStaysReadable(t *testing.T) {
	for _, in := range []string{
		`token := parseToken(r.Header.Get("Authorization"))`,
		`if password == user.PasswordHash {`,
		`secret = os.environ["JWT_SECRET"]`,
		`tokenTTL = 15 * time.Minute`,
		`password: "${DB_PASSWORD}"`,
	} {
		if out := MaskCodeSecrets(in); out != in {
			t.Errorf("hidden: %s\n => %s", in, out)
		}
	}
	for _, in := range []string{
		`const jwtSecret = "S3CRET-value-123"`,
		`password = 'S3CRET'`,
	} {
		if out := MaskCodeSecrets(in); strings.Contains(out, "S3CRET") {
			t.Errorf("shown: %s\n => %s", in, out)
		}
	}
}

func TestPersonalDataIsMasked(t *testing.T) {
	out := MaskPII(`user jane.doe@example.test (+251 911 234 567) from 8.8.8.8 and 2001:4860:4860::8888 card 4111 1111 1111 1111 {"first_name":"Jane","last_name":"Doe","home_address":"12 Main"}`)
	for _, leak := range []string{"jane.doe", "911 234", "8.8.8.8", "4860", "4111", "Jane", "Doe", "12 Main"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q is visible in %s", leak, out)
		}
	}
	// Seen in a check of a real query: LogQL escapes the dots of an address.
	for _, in := range []string{`{app="auth"} |~ "(?i)jane\\.doe@example\\.test"`, `{"query":"jane\\\\.doe@example\\\\.co\\\\.uk"}`} {
		if out := MaskPII(in); strings.Contains(out, "jane") || strings.Contains(out, "doe") {
			t.Errorf("an escaped address is visible: %s", out)
		}
	}
	in := `2026-01-31T08:15:30.123Z ip_address=10.0.4.7 user_id=42 {"username":"clerk"} trace 4bf92f3577b34da6a3ce929d0e0e4736 id 1769846400123 adobe=1 address: 127.0.0.1:8080`
	if got := MaskPII(in); got != in {
		t.Errorf("hidden:\n%s\n%s", in, got)
	}
}
