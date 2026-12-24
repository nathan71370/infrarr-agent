//go:build testing

package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/henrygd/beszel/internal/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func httpSpec(target string) common.ProbeSpec {
	return common.ProbeSpec{Type: "http", Target: target, TimeoutS: 5, ExpectStatus: "200-299"}
}

func oneProbe(spec common.ProbeSpec) common.ProbeResult {
	return runProbes(context.Background(), []common.ProbeSpec{spec})[0]
}

func TestStatusExpected(t *testing.T) {
	for _, c := range []struct {
		expect string
		status int
		want   bool
	}{
		{"200-399", 200, true}, {"200-399", 399, true}, {"200-399", 404, false},
		{"200,204", 204, true}, {"200,204", 201, false},
		{"200-299,401", 401, true}, {" 200 - 299 , 401 ", 250, true},
		{"", 302, true}, {"", 500, false},
	} {
		got, err := statusExpected(c.expect, c.status)
		require.NoError(t, err, c.expect)
		assert.Equal(t, c.want, got, "%q %d", c.expect, c.status)
	}
	for _, bad := range []string{"abc", "200-", "20", "300-200", "200,,204", "99", "600"} {
		_, err := statusExpected(bad, 200)
		assert.Error(t, err, bad)
	}
}

func TestProbeHTTP(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "all is well") })
	mux.HandleFunc("/broken", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ok", http.StatusFound) })
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop", http.StatusFound) })
	mux.HandleFunc("/away", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "ftp://example.invalid/")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, _ *http.Request) {
		chunk := []byte(strings.Repeat("x", 64<<10))
		for i := 0; i < 32; i++ { // 2 MiB, the keyword after the first one
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
		fmt.Fprint(w, "needle")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	t.Run("expected status", func(t *testing.T) {
		r := oneProbe(httpSpec(srv.URL + "/ok"))
		assert.True(t, r.Ok)
		assert.Empty(t, r.Error)
		assert.Equal(t, int64(0), r.Cert, "plain http has no certificate to watch")
	})
	t.Run("unexpected status", func(t *testing.T) {
		r := oneProbe(httpSpec(srv.URL + "/broken"))
		assert.False(t, r.Ok)
		assert.Equal(t, "status 500", r.Error)
	})
	t.Run("keyword", func(t *testing.T) {
		spec := httpSpec(srv.URL + "/ok")
		spec.Keyword = "is well"
		assert.True(t, oneProbe(spec).Ok)
		spec.Keyword = "absent"
		assert.Equal(t, "keyword missing", oneProbe(spec).Error)
	})
	t.Run("keyword beyond the first MiB is not read", func(t *testing.T) {
		spec := httpSpec(srv.URL + "/big")
		spec.Keyword = "needle"
		assert.Equal(t, "keyword missing", oneProbe(spec).Error)
	})
	t.Run("redirects", func(t *testing.T) {
		assert.True(t, oneProbe(httpSpec(srv.URL+"/moved")).Ok)
		assert.Equal(t, "too many redirects", oneProbe(httpSpec(srv.URL+"/loop")).Error)
		assert.Equal(t, "bad redirect", oneProbe(httpSpec(srv.URL+"/away")).Error)
	})
	t.Run("timeout", func(t *testing.T) {
		spec := httpSpec(srv.URL + "/slow")
		spec.TimeoutS = 1
		start := time.Now()
		r := oneProbe(spec)
		assert.Equal(t, "timeout", r.Error)
		assert.Less(t, time.Since(start), 3*time.Second)
	})
	t.Run("refused", func(t *testing.T) {
		assert.Equal(t, "refused", oneProbe(httpSpec("http://"+closedAddr(t)+"/")).Error)
	})
	t.Run("dns", func(t *testing.T) {
		assert.Equal(t, "dns", oneProbe(httpSpec("http://no-such-host.invalid/")).Error)
	})
}

func TestProbeHTTPS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") }))
	defer srv.Close()

	t.Run("untrusted certificate", func(t *testing.T) {
		r := oneProbe(httpSpec(srv.URL))
		assert.Equal(t, "tls", r.Error)
		assert.Equal(t, srv.Certificate().NotAfter.UnixMilli(), r.Cert, "the date is read even when the certificate is refused")
	})
	t.Run("TLS errors ignored", func(t *testing.T) {
		spec := httpSpec(srv.URL)
		spec.IgnoreTLS = true
		r := oneProbe(spec)
		assert.True(t, r.Ok, r.Error)
		assert.Equal(t, int64(0), r.Cert, "nothing to watch when TLS errors are ignored")
	})
}

func TestProbeTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	assert.True(t, oneProbe(common.ProbeSpec{Type: "tcp", Target: ln.Addr().String(), TimeoutS: 2}).Ok)
	assert.Equal(t, "refused", oneProbe(common.ProbeSpec{Type: "tcp", Target: closedAddr(t), TimeoutS: 2}).Error)
}

func TestProbeBadSpec(t *testing.T) {
	for name, spec := range map[string]common.ProbeSpec{
		"unknown type":   {Type: "ftp", Target: "example.invalid:21", TimeoutS: 5},
		"empty target":   {Type: "http", Target: "", TimeoutS: 5},
		"no scheme":      {Type: "http", Target: "example.invalid/x", TimeoutS: 5},
		"file scheme":    {Type: "http", Target: "file:///etc/passwd", TimeoutS: 5},
		"zero timeout":   {Type: "http", Target: "http://example.invalid/", TimeoutS: 0},
		"long timeout":   {Type: "http", Target: "http://example.invalid/", TimeoutS: 61},
		"bad expect":     {Type: "http", Target: "http://example.invalid/", TimeoutS: 5, ExpectStatus: "two hundred"},
		"tcp no port":    {Type: "tcp", Target: "example.invalid", TimeoutS: 5},
		"tcp port range": {Type: "tcp", Target: "example.invalid:70000", TimeoutS: 5},
	} {
		r := oneProbe(spec)
		assert.False(t, r.Ok, name)
		assert.Equal(t, "bad spec", r.Error, name)
	}
}

func TestRunProbesKeepsOrderAndIsolatesBadSpecs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/odd") {
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	specs := make([]common.ProbeSpec, 25)
	for i := range specs {
		path := "/even"
		if i%2 == 1 {
			path = "/odd"
		}
		specs[i] = httpSpec(srv.URL + path)
	}
	specs[7] = common.ProbeSpec{Type: "nope"}
	results := runProbes(context.Background(), specs)
	require.Len(t, results, 25)
	for i, r := range results {
		switch {
		case i == 7:
			assert.Equal(t, "bad spec", r.Error)
		case i%2 == 1:
			assert.Equal(t, "status 503", r.Error, i)
		default:
			assert.True(t, r.Ok, i)
		}
	}
}

func probesRequest(t *testing.T, specs []common.ProbeSpec) (*HandlerContext, *common.ProbesAnswer) {
	t.Helper()
	data, err := cbor.Marshal(common.ProbesRequest{Probes: specs})
	require.NoError(t, err)
	answer := &common.ProbesAnswer{}
	return &HandlerContext{
		Agent:   &Agent{},
		Request: &common.HubRequest[cbor.RawMessage]{Action: common.RunProbes, Data: data},
		SendResponse: func(data any, _ *uint32) error {
			*answer = data.(common.ProbesAnswer)
			return nil
		},
	}, answer
}

func TestRunProbesHandler(t *testing.T) {
	t.Setenv("INFRARR_AGENT_SKIP_PROBES", "")
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	t.Run("answers one result per spec", func(t *testing.T) {
		hctx, answer := probesRequest(t, []common.ProbeSpec{httpSpec(srv.URL), {Type: "tcp", Target: closedAddr(t), TimeoutS: 2}})
		require.NoError(t, (&RunProbesHandler{}).Handle(hctx))
		require.Len(t, answer.Results, 2)
		assert.True(t, answer.Results[0].Ok)
		assert.Equal(t, "refused", answer.Results[1].Error)
	})
	t.Run("wire keys", func(t *testing.T) {
		// What the dashboard sends: integer keys, the request under key 0.
		data, err := cbor.Marshal(map[int]any{0: []map[int]any{{0: "http", 1: srv.URL, 2: 5, 3: "200-299", 4: "", 5: false}}})
		require.NoError(t, err)
		hctx, answer := probesRequest(t, nil)
		hctx.Request.Data = data
		require.NoError(t, (&RunProbesHandler{}).Handle(hctx))
		require.Len(t, answer.Results, 1)
		assert.True(t, answer.Results[0].Ok, answer.Results[0].Error)
		encoded, err := cbor.Marshal(answer)
		require.NoError(t, err)
		var raw map[int][]map[int]any
		require.NoError(t, cbor.Unmarshal(encoded, &raw))
		require.Len(t, raw[0], 1)
		assert.Len(t, raw[0][0], 4, "ok, ms, error, cert")
	})
	t.Run("no spec", func(t *testing.T) {
		hctx, answer := probesRequest(t, nil)
		require.NoError(t, (&RunProbesHandler{}).Handle(hctx))
		assert.Empty(t, answer.Results)
	})
	t.Run("too many specs", func(t *testing.T) {
		hctx, _ := probesRequest(t, make([]common.ProbeSpec, 101))
		assert.ErrorContains(t, (&RunProbesHandler{}).Handle(hctx), "too many probes")
	})
	t.Run("garbage data", func(t *testing.T) {
		hctx, _ := probesRequest(t, nil)
		hctx.Request.Data = cbor.RawMessage{0x63, 'a', 'b', 'c'}
		assert.Error(t, (&RunProbesHandler{}).Handle(hctx))
	})
	t.Run("turned off", func(t *testing.T) {
		t.Setenv("INFRARR_AGENT_SKIP_PROBES", "true")
		hctx, _ := probesRequest(t, []common.ProbeSpec{httpSpec(srv.URL)})
		assert.ErrorIs(t, (&RunProbesHandler{}).Handle(hctx), errProbesDisabled)
	})
}

// closedAddr returns a local address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}
