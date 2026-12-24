package access

import (
	"bytes"
	"context"
	"golang.org/x/crypto/ssh"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
)

var versionPattern = regexp.MustCompile(`^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}$`)

// SSHProbe runs exactly one read-only operation. The injectable transport
// allows an in-memory test peer without consulting ssh_config or agent keys.
type SSHProbe struct {
	// Algorithms are obtained with trusted enrollment, keyed by the pinned
	// fingerprint. Never learn a preference from a failed connection.
	HostKeyAlgorithm map[string]string
	Dial             func(context.Context, string) (net.Conn, error)
}

func (p SSHProbe) Probe(ctx context.Context, d Destination, key []byte) (string, error) {
	if p.Dial == nil || ctx.Err() != nil {
		return "", ErrDenied
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return "", ErrUnavailable
	}
	cfg := &ssh.ClientConfig{User: d.Login, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
		if ssh.FingerprintSHA256(k) != d.Pin {
			return ErrDenied
		}
		return nil
	}}
	if alg, ok := p.HostKeyAlgorithm[d.Pin]; ok {
		switch alg {
		case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512:
			cfg.HostKeyAlgorithms = []string{alg}
		default:
			return "", ErrDenied
		}
	}
	addr := net.JoinHostPort(d.Address, strconv.Itoa(d.Port))
	raw, err := p.Dial(ctx, addr)
	if err != nil {
		return "", ErrUnavailable
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	conn, ch, req, err := ssh.NewClientConn(raw, addr, cfg)
	if err != nil {
		return "", ErrUnavailable
	}
	client := ssh.NewClient(conn, ch, req)
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return "", ErrUnavailable
	}
	defer session.Close()
	var out boundedOutput
	session.Stdout = &out
	session.Stderr = io.Discard
	if ctx.Err() != nil || session.Run("codex --version") != nil {
		return "", ErrUnavailable
	}
	line := strings.TrimSpace(out.String())
	version, ok := strings.CutPrefix(line, "codex-cli ")
	if !ok || !versionPattern.MatchString(version) {
		return "", ErrUnavailable
	}
	return version, nil
}

type boundedOutput struct{ buf bytes.Buffer }

func (o *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > 64-o.buf.Len() {
		return 0, io.ErrShortBuffer
	}
	return o.buf.Write(p)
}
func (o *boundedOutput) String() string { return o.buf.String() }
