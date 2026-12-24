package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/fxamacker/cbor/v2"
	"github.com/henrygd/beszel/internal/common"
)

// Bounds of a RunProbes request and of each check.
const (
	probesMaxSpecs     = 100
	probesConcurrency  = 10
	probeMaxTimeoutS   = 60
	probeMaxRedirects  = 5
	probeBodyCap       = 1 << 20 // bytes of body read to look for a keyword
	probeErrorMax      = 120     // characters of a free-text error
	probeMaxTargetLen  = 2048
	probeMaxKeywordLen = 512
	probeMaxExpectLen  = 200
	probeCertUnread    = -1
	probeCertNone      = 0
	probeErrBadSpec    = "bad spec"
)

// errProbesDisabled is answered to RunProbes when SKIP_PROBES=true.
var errProbesDisabled = errors.New("probes disabled by setting")

// RunProbesHandler runs the HTTP and TCP checks the caller lists, from this
// machine, and answers one verdict per check. It answers nothing of what a
// target sent back.
type RunProbesHandler struct{}

func (h *RunProbesHandler) Handle(hctx *HandlerContext) error {
	if settingTrue("SKIP_PROBES") {
		return errProbesDisabled
	}
	var req common.ProbesRequest
	if err := cbor.Unmarshal(hctx.Request.Data, &req); err != nil {
		return errors.New("bad request data")
	}
	if len(req.Probes) > probesMaxSpecs {
		return fmt.Errorf("too many probes: %d (at most %d)", len(req.Probes), probesMaxSpecs)
	}
	results := runProbes(context.Background(), req.Probes)
	return hctx.SendResponse(common.ProbesAnswer{Results: results}, hctx.RequestID)
}

// runProbes runs every check, at most probesConcurrency at a time, and
// returns the results in the order of specs. It returns once all are done,
// which each check's own timeout bounds.
func runProbes(ctx context.Context, specs []common.ProbeSpec) []common.ProbeResult {
	results := make([]common.ProbeResult, len(specs))
	slots := make(chan struct{}, probesConcurrency)
	var wg sync.WaitGroup
	for i := range specs {
		wg.Add(1)
		slots <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-slots }()
			results[i] = runProbe(ctx, specs[i])
		}(i)
	}
	wg.Wait()
	return results
}

// runProbe runs one check within its timeout. It never panics the agent.
func runProbe(ctx context.Context, spec common.ProbeSpec) (result common.ProbeResult) {
	defer func() {
		if r := recover(); r != nil {
			result = common.ProbeResult{Error: "internal error"}
		}
	}()
	if !validProbeSpec(spec) {
		return common.ProbeResult{Error: probeErrBadSpec}
	}
	timeout := time.Duration(spec.TimeoutS) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	var errText string
	cert := int64(probeCertNone)
	switch spec.Type {
	case "http":
		errText, cert = checkHTTP(ctx, spec, start.Add(timeout))
	case "tcp":
		errText = checkTCP(ctx, spec.Target)
	}
	return common.ProbeResult{Ok: errText == "", Ms: time.Since(start).Milliseconds(), Error: errText, Cert: cert}
}

// validProbeSpec checks what can be checked without the network.
func validProbeSpec(spec common.ProbeSpec) bool {
	if spec.TimeoutS < 1 || spec.TimeoutS > probeMaxTimeoutS {
		return false
	}
	if spec.Target == "" || len(spec.Target) > probeMaxTargetLen || len(spec.Keyword) > probeMaxKeywordLen || len(spec.ExpectStatus) > probeMaxExpectLen {
		return false
	}
	switch spec.Type {
	case "http":
		u, err := url.Parse(spec.Target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return false
		}
		_, err = statusExpected(spec.ExpectStatus, 200)
		return err == nil
	case "tcp":
		host, port, err := net.SplitHostPort(spec.Target)
		if err != nil || host == "" {
			return false
		}
		n, err := strconv.Atoi(port)
		return err == nil && n >= 1 && n <= 65535
	}
	return false
}

// statusExpected reports whether status is in expect, a comma-separated list
// of codes and ranges ("200-399", "200,204", "200-299,401"). An empty expect
// means "200-399". It returns an error for a list it cannot read.
func statusExpected(expect string, status int) (bool, error) {
	expect = strings.TrimSpace(expect)
	if expect == "" {
		expect = "200-399"
	}
	matched := false
	for _, part := range strings.Split(expect, ",") {
		part = strings.TrimSpace(part)
		low, high, isRange := strings.Cut(part, "-")
		lo, err := parseStatus(low)
		if err != nil {
			return false, err
		}
		hi := lo
		if isRange {
			if hi, err = parseStatus(high); err != nil {
				return false, err
			}
		}
		if lo > hi {
			return false, errors.New("bad status range")
		}
		if status >= lo && status <= hi {
			matched = true
		}
	}
	return matched, nil
}

func parseStatus(s string) (int, error) {
	s = strings.TrimSpace(s)
	if len(s) != 3 {
		return 0, errors.New("bad status")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 100 || n > 599 {
		return 0, errors.New("bad status")
	}
	return n, nil
}

// checkHTTP GETs the URL, following up to probeMaxRedirects redirects by
// hand, then checks the status and, with a keyword, the first MiB of the
// body. It returns the error ("" when the check passed) and the certificate
// value of ProbeResult.Cert.
func checkHTTP(ctx context.Context, spec common.ProbeSpec, deadline time.Time) (string, int64) {
	first, _ := url.Parse(spec.Target)
	watchCert := first.Scheme == "https" && !spec.IgnoreTLS

	// The certificate is read on a connection of its own, without
	// verification, so an expired or mismatched one still tells its date.
	certCh := make(chan int64, 1)
	if watchCert {
		go func() { certCh <- readCertExpiry(ctx, first) }()
	}

	errText := httpVerdict(ctx, spec, first)

	cert := int64(probeCertNone)
	if watchCert {
		select {
		case cert = <-certCh:
		case <-time.After(time.Until(deadline)):
			cert = probeCertUnread
		}
	}
	return errText, cert
}

// httpVerdict is the request part of checkHTTP: "" when the check passed.
func httpVerdict(ctx context.Context, spec common.ProbeSpec, first *url.URL) string {
	transport := &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: spec.IgnoreTLS}, //nolint:gosec // asked by the probe's owner
		ResponseHeaderTimeout: time.Duration(spec.TimeoutS) * time.Second,
		ForceAttemptHTTP2:     true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	current := first
	for hop := 0; ; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current.String(), nil)
		if err != nil {
			return "bad url"
		}
		req.Header.Set("User-Agent", "infrarr-agent-probe")
		resp, err := client.Do(req)
		if err != nil {
			return probeErrorCode(ctx, err)
		}
		if isRedirect(resp.StatusCode) && resp.Header.Get("Location") != "" {
			_ = resp.Body.Close()
			if hop >= probeMaxRedirects {
				return "too many redirects"
			}
			next, err := current.Parse(resp.Header.Get("Location"))
			if err != nil || (next.Scheme != "http" && next.Scheme != "https") {
				return "bad redirect"
			}
			current = next
			continue
		}
		defer resp.Body.Close()
		if ok, _ := statusExpected(spec.ExpectStatus, resp.StatusCode); !ok {
			return fmt.Sprintf("status %d", resp.StatusCode)
		}
		if spec.Keyword != "" {
			body, err := io.ReadAll(io.LimitReader(resp.Body, probeBodyCap))
			if err != nil && len(body) == 0 {
				return probeErrorCode(ctx, err)
			}
			if !bytes.Contains(body, []byte(spec.Keyword)) {
				return "keyword missing"
			}
		}
		return ""
	}
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// readCertExpiry returns the expiry (unix ms) of the certificate the host
// presents, or probeCertUnread.
func readCertExpiry(ctx context.Context, u *url.URL) int64 {
	port := u.Port()
	if port == "" {
		port = "443"
	}
	dialer := &tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, ServerName: u.Hostname()}} //nolint:gosec // read-only: the date of whatever is presented
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return probeCertUnread
	}
	defer conn.Close()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return probeCertUnread
	}
	certs := tlsConn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return probeCertUnread
	}
	return certs[0].NotAfter.UnixMilli()
}

// checkTCP connects to host:port: "" when the connection opened.
func checkTCP(ctx context.Context, target string) string {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return probeErrorCode(ctx, err)
	}
	_ = conn.Close()
	return ""
}

// probeErrorCode turns a network or TLS error into a short code, else into
// the first line of its message, at most probeErrorMax characters.
func probeErrorCode(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns"
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "reset"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "unreachable"
	}
	var certErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalidErr x509.CertificateInvalidError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	if errors.As(err, &certErr) || errors.As(err, &unknownAuthority) || errors.As(err, &hostErr) || errors.As(err, &invalidErr) || errors.As(err, &recordErr) || errors.As(err, &alertErr) {
		return "tls"
	}
	// The client wraps its errors with the method and URL: the caller knows them.
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	return probeOneLine(err.Error())
}

// probeOneLine keeps the first line, without control characters, cut at
// probeErrorMax characters.
func probeOneLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	line = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, line))
	if runes := []rune(line); len(runes) > probeErrorMax {
		line = string(runes[:probeErrorMax])
	}
	if line == "" {
		return "error"
	}
	return line
}
