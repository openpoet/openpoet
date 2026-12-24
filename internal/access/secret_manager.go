package access

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"strconv"
	"time"
)

// SecretManagerVault reads only the pilot resource owned by ops/access-vault.
// The installer supplies an authenticated, context-aware transport. No ambient
// credentials, selectable endpoint, redirects, aliases or local fallback.
type SecretManagerVault struct {
	transport    http.RoundTripper
	name, handle string
	expires      time.Time
	timeout      time.Duration
}

var _ Vault = (*SecretManagerVault)(nil)

func NewSecretManagerVault(transport http.RoundTripper, projectNumber, version string, expires time.Time) (*SecretManagerVault, error) {
	for _, s := range []string{projectNumber, version} {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 || strconv.FormatInt(n, 10) != s {
			return nil, ErrDenied
		}
	}
	if transport == nil || expires.IsZero() {
		return nil, ErrDenied
	}
	const secret = "openpoet-pilot-codex-version"
	return &SecretManagerVault{
		transport: transport,
		name:      "projects/" + projectNumber + "/secrets/" + secret + "/versions/" + version,
		handle:    "gsm:" + projectNumber + ":" + secret + ":" + version,
		expires:   expires,
		timeout:   5 * time.Second,
	}, nil
}

// Handle is the non-secret reference for enrollment. Changing the configured
// project or version never silently redirects an existing grant.
func (v *SecretManagerVault) Handle() string { return v.handle }

func (v *SecretManagerVault) With(ctx context.Context, ref string, use func([]byte) error) (err error) {
	if v == nil || v.transport == nil || ref != v.handle || use == nil {
		return ErrDenied
	}
	if ctx.Err() != nil || !time.Now().Before(v.expires) {
		return ErrUnavailable
	}
	// A failed connector or executor must not expose diagnostic text, even
	// through the server's panic logger.
	defer func() {
		if recover() != nil {
			err = ErrUnavailable
		}
	}()
	var result secretResponse
	defer func() { clear(result.Payload.Data[:cap(result.Payload.Data)]) }()
	if err := v.read(ctx, &result); err != nil {
		return err
	}
	if ctx.Err() != nil || !time.Now().Before(v.expires) {
		return ErrUnavailable
	}
	data := result.Payload.Data
	switch use(data[:len(data):len(data)]) {
	case nil:
		return nil
	case ErrDenied:
		return ErrDenied
	default:
		return ErrUnavailable
	}
}

// Decode directly into owned bytes, including on partial decode failure.
// The Secret Manager REST API returns a JSON string in standard base64.
type secretBytes []byte

func (p *secretBytes) UnmarshalJSON(raw []byte) error {
	if *p != nil || len(raw) < 3 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return ErrUnavailable
	}
	src := raw[1 : len(raw)-1]
	*p = make([]byte, base64.StdEncoding.DecodedLen(len(src)))
	n, err := base64.StdEncoding.Strict().Decode(*p, src)
	if err != nil || n == 0 || n > 64<<10 {
		return ErrUnavailable
	}
	*p = (*p)[:n]
	return nil
}

type secretResponse struct {
	Name    string
	Payload struct {
		Data secretBytes
		CRC  *uint32 `json:"dataCrc32c,string"`
	}
}

func (v *SecretManagerVault) read(ctx context.Context, result *secretResponse) error {
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://secretmanager.googleapis.com/v1/"+v.name+":access", nil)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.transport.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || resp.Body == nil {
		return ErrUnavailable
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrDenied
	case http.StatusOK:
	default:
		return ErrUnavailable
	}
	// 64 KiB plus base64 expansion and envelope. Wipe the complete buffer
	// (including partial reads) before the executor gets the decoded bytes.
	buf := make([]byte, 96<<10)
	defer clear(buf)
	n, err := io.ReadFull(resp.Body, buf)
	if err != io.ErrUnexpectedEOF || ctx.Err() != nil {
		return ErrUnavailable
	}
	if json.Unmarshal(buf[:n], result) != nil || result.Name != v.name ||
		len(result.Payload.Data) == 0 || result.Payload.CRC == nil ||
		crc32.Checksum(result.Payload.Data, crc32.MakeTable(crc32.Castagnoli)) != *result.Payload.CRC || ctx.Err() != nil {
		return ErrUnavailable
	}
	return nil
}
