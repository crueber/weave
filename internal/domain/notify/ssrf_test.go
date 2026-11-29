package notify_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crueber/weave/internal/domain/notify"
	"github.com/crueber/weave/internal/ops"
)

func stubDNS(t *testing.T, m map[string][]string) {
	t.Helper()
	old := notify.LookupIP
	notify.LookupIP = func(_ context.Context, host string) ([]net.IP, error) {
		v, ok := m[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		var out []net.IP
		for _, s := range v {
			out = append(out, net.ParseIP(s))
		}
		return out, nil
	}
	t.Cleanup(func() { notify.LookupIP = old })
}

func create(w *world, url string) error {
	_, err := ops.Call(w.bob, "notification_service.create", &notify.ServiceCreateIn{URL: url, Format: "text"})
	return err
}

func TestNotificationDestinationPolicy(t *testing.T) {
	stubDNS(t, map[string][]string{
		"public.example.com":   {"93.184.216.34"},
		"nas.lan":              {"192.168.1.20"},
		"evil.example.com":     {"127.0.0.1"},
		"mixed.example.com":    {"93.184.216.34", "169.254.169.254"},
		"v6loop.example.com":   {"::1"},
		"mapped.example.com":   {"::ffff:127.0.0.1"},
		"ec2v6.example.com":    {"fd00:ec2::254"},
		"unspec.example.com":   {"0.0.0.0"},
		"linklocal6.example.c": {"fe80::1"},
	})
	w := seed(t)
	blocked := []string{
		"generic://127.0.0.1/hook", "generic://127.1.2.3:8080/hook", "generic://[::1]/hook",
		"generic://169.254.169.254/latest/meta-data", "generic://[fe80::1]/x", "generic://[fd00:ec2::254]/x",
		"generic://0.0.0.0/x", "generic://[::]/x", "generic://localhost/x", "generic://foo.localhost/x",
		"generic://metadata.google.internal/x", "generic://instance-data/x", "generic://[::ffff:127.0.0.1]/x",
		"smtp://user:pw@127.0.0.1:25/?fromAddress=a@b.c&toAddresses=d@e.f",
		"ntfy://:tok@169.254.169.254/topic", "gotify://localhost/token",
		"generic://unresolvable.invalid/x", // dialled host that does not resolve: fail closed
		"generic://evil.example.com/x", "generic://mixed.example.com/x", "generic://v6loop.example.com/x",
		"generic://mapped.example.com/x", "generic://ec2v6.example.com/x", "generic://unspec.example.com/x",
	}
	for _, u := range blocked {
		err := create(w, u)
		if err == nil {
			t.Errorf("%s: accepted, want refused", u)
		} else if strings.Contains(err.Error(), "refused") || strings.Contains(err.Error(), "dial") {
			t.Errorf("%s: error leaks detail: %v", u, err)
		}
	}
	allowed := []string{
		"generic://public.example.com/hook", "generic://93.184.216.34/x", "generic://nas.lan:8080/x", // LAN by name
		"ntfy://:tok@10.0.0.5/topic", "gotify://192.168.1.20/token", "generic://172.16.5.5/x", // RFC1918 literals
		"discord://token@123456789", "slack://AAAAAAAAA/BBBBBBBBB/cccccccccccccccccccccccc", // token-style: host never dialled, unresolvable is fine
	}
	for _, u := range allowed {
		if err := create(w, u); err != nil {
			t.Errorf("%s: refused: %v", u, err)
		}
	}
}

func TestDestinationTargetsIncludeQueryHosts(t *testing.T) {
	got := notify.DestinationHostsForTest("teams://g@t/a/b/c?host=127.0.0.1:8443&url=http://169.254.169.254/x")
	want := map[string]bool{"t": true, "127.0.0.1": true, "169.254.169.254": true}
	if len(got) != len(want) {
		t.Fatalf("hosts = %v", got)
	}
	for _, h := range got {
		if !want[h] {
			t.Errorf("unexpected host %q in %v", h, got)
		}
	}
	// case-insensitive query keys
	gotUpper := notify.DestinationHostsForTest("teams://g@t/a/b/c?HOST=127.0.0.1:8443&URL=http://169.254.169.254/x&Server=localhost&Domain=metadata.google.internal")
	wantUpper := map[string]bool{"t": true, "127.0.0.1": true, "169.254.169.254": true, "localhost": true, "metadata.google.internal": true}
	if len(gotUpper) != len(wantUpper) {
		t.Fatalf("upper hosts = %v", gotUpper)
	}
	for _, h := range gotUpper {
		if !wantUpper[h] {
			t.Errorf("unexpected upper host %q in %v", h, gotUpper)
		}
	}
	// malformed URL fails closed
	if err := notify.CheckDestinationForTest(context.Background(), "://malformed"); !errors.Is(err, notify.ErrDestinationNotAllowed) {
		t.Fatalf("malformed URL err = %v, want ErrDestinationNotAllowed", err)
	}
}

func TestNotificationDestinationBlockPrivateAndAllowlist(t *testing.T) {
	stubDNS(t, map[string][]string{"nas.lan": {"192.168.1.20"}, "evil.example.com": {"127.0.0.1"}, "cg.example.com": {"100.64.1.1"}})
	w := seed(t)
	t.Setenv("WEAVE_NOTIFY_BLOCK_PRIVATE", "true")
	for _, u := range []string{"generic://10.1.2.3/x", "generic://192.168.0.1/x", "generic://172.20.0.1/x", "generic://nas.lan/x", "generic://[fd12::1]/x", "generic://cg.example.com/x"} {
		if err := create(w, u); err == nil {
			t.Errorf("%s: accepted with WEAVE_NOTIFY_BLOCK_PRIVATE=true", u)
		}
	}
	// allowlist (host name, IP, CIDR, wildcard) overrides every block
	t.Setenv("WEAVE_NOTIFY_ALLOW_HOSTS", "nas.lan, 127.0.0.1, 10.9.0.0/16 ;*.corp.example")
	for _, u := range []string{"generic://nas.lan/x", "generic://127.0.0.1:9/x", "generic://10.9.4.4/x", "generic://ntfy.corp.example/x", "generic://evil.example.com/x"} {
		err := create(w, u)
		if u == "generic://evil.example.com/x" { // resolves to 127.0.0.1 which is allow-listed as an IP
			if err != nil {
				t.Errorf("%s: %v", u, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: refused despite allowlist: %v", u, err)
		}
	}
	if err := create(w, "generic://10.8.0.1/x"); err == nil {
		t.Error("10.8.0.1 is outside the allowed CIDR and private IPs are blocked")
	}
}

func TestNotificationSendTimeRecheckAndGenericError(t *testing.T) {
	m := map[string][]string{"hook.example.com": {"93.184.216.34"}}
	stubDNS(t, m)
	w := seed(t)
	called := 0
	oldSender := notify.Sender
	notify.Sender = func(url, title, body string) error {
		called++
		return errors.New("dial tcp 10.0.0.9:25: connect: connection refused")
	}
	t.Cleanup(func() { notify.Sender = oldSender })

	svc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{URL: "generic://hook.example.com/x", Format: "text"})
	if err != nil {
		t.Fatal(err)
	}
	// connection failure: generic message, no detail
	_, err = ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: svc.ID})
	if err == nil || !strings.Contains(err.Error(), notify.GenericDeliveryError) || strings.Contains(err.Error(), "refused") || strings.Contains(err.Error(), "10.0.0.9") {
		t.Fatalf("test error = %v, want only %q", err, notify.GenericDeliveryError)
	}
	if called != 1 {
		t.Fatalf("sender called %d times", called)
	}
	// DNS now points at the metadata address (rebinding after saving): refused before sending, same generic error
	m["hook.example.com"] = []string{"169.254.169.254"}
	called = 0
	_, err = ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: svc.ID})
	if err == nil || !strings.Contains(err.Error(), notify.GenericDeliveryError) {
		t.Fatalf("rebinding error = %v", err)
	}
	if called != 0 {
		t.Fatal("the sender must not be called for a blocked destination")
	}
	// updating an existing service to a blocked URL is refused too
	bad := "generic://127.0.0.1/x"
	if _, err := ops.Call(w.bob, "notification_service.update", &notify.ServiceUpdateIn{ID: svc.ID, URL: &bad}); err == nil {
		t.Fatal("update to loopback accepted")
	}
}

func TestNotificationServiceTestStrictSSRFAndGenericErrors(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/ok", "/topic":
			rw.WriteHeader(200)
		case "/err500":
			rw.WriteHeader(500)
			_, _ = rw.Write([]byte("SECRET_UPSTREAM_BODY 10.99.88.77"))
		case "/redir-meta":
			http.Redirect(rw, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		case "/redir-loop":
			http.Redirect(rw, r, "http://127.0.0.1:"+strings.Split(r.Host, ":")[1]+"/stolen", http.StatusFound)
		case "/redir-priv":
			http.Redirect(rw, r, "http://evil.test/stolen", http.StatusFound)
		default:
			rw.WriteHeader(200)
		}
	}))
	defer srv.Close()
	n := fakeNet(t, srv)
	port := strings.Split(strings.TrimPrefix(srv.URL, "http://"), ":")[1]
	w := seed(t)

	// Extra blocked ranges (0.0.0.0/8, broadcast, NAT64, 6to4) are refused at create time too.
	for _, u := range []string{
		"generic://0.1.2.3/x",
		"generic://255.255.255.255/x",
		"generic://[64:ff9b::7f00:1]/x",
		"generic://[2002:7f00:1::]/x",
	} {
		if err := create(w, u); err == nil {
			t.Errorf("%s: accepted, want refused", u)
		}
	}

	// Happy path through strict checked-IP dialer (dials pubIP, not loopback directly).
	okSvc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{
		URL: "generic://good.test:" + port + "/ok?disabletls=yes", Format: "text",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: okSvc.ID}); err != nil {
		t.Fatalf("generic test send: %v", err)
	}
	if !n.dialedAny(pubIP + ":") {
		t.Fatal("generic notification did not dial through strict checked-IP dialer")
	}

	// ntfy also goes through strict checked-IP dialer.
	ntfySvc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{
		URL: "ntfy://good.test:" + port + "/topic?scheme=http", Format: "text",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: ntfySvc.ID}); err != nil {
		t.Fatalf("ntfy test send: %v", err)
	}

	// Upstream 500 error body / status details must NOT leak to caller.
	errSvc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{
		URL: "generic://good.test:" + port + "/err500?disabletls=yes", Format: "text",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: errSvc.ID})
	if err == nil || !strings.Contains(err.Error(), notify.GenericDeliveryError) ||
		strings.Contains(err.Error(), "500") || strings.Contains(err.Error(), "SECRET_UPSTREAM_BODY") || strings.Contains(err.Error(), "10.99.88.77") {
		t.Fatalf("500 error leaked detail: %v", err)
	}

	// Dial failure ("connection refused" / internal IP) must NOT leak to caller.
	n.set("closed.test", "198.51.100.7") // WebhookDialer refuses everything except pubIP
	closedSvc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{
		URL: "generic://closed.test:9/x?disabletls=yes", Format: "text",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: closedSvc.ID})
	if err == nil || !strings.Contains(err.Error(), notify.GenericDeliveryError) ||
		strings.Contains(err.Error(), "refused") || strings.Contains(err.Error(), "198.51.100.7") {
		t.Fatalf("dial error leaked detail: %v", err)
	}

	// HTTP redirects to cloud metadata or loopback are blocked by strictDial on the redirect hop.
	for _, p := range []string{"/redir-meta", "/redir-loop"} {
		rSvc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{
			URL: "generic://good.test:" + port + p + "?disabletls=yes", Format: "text",
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: rSvc.ID})
		if err == nil || !strings.Contains(err.Error(), notify.GenericDeliveryError) {
			t.Fatalf("redirect %s: err = %v, want GenericDeliveryError", p, err)
		}
	}
	// With WEAVE_NOTIFY_BLOCK_PRIVATE=true, redirect to RFC 1918 private host is blocked too.
	t.Setenv("WEAVE_NOTIFY_BLOCK_PRIVATE", "true")
	rpSvc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{
		URL: "generic://good.test:" + port + "/redir-priv?disabletls=yes", Format: "text",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: rpSvc.ID})
	if err == nil || !strings.Contains(err.Error(), notify.GenericDeliveryError) {
		t.Fatalf("redirect to private with WEAVE_NOTIFY_BLOCK_PRIVATE=true: %v", err)
	}

	mu.Lock()
	for _, h := range hits {
		if h == "/stolen" {
			t.Fatal("redirect to blocked destination was followed")
		}
	}
	mu.Unlock()
	if n.dialedAny("127.") || n.dialedAny("169.254.") || n.dialedAny("10.") {
		t.Fatal("strict notification dialer connected to a blocked address")
	}

	// DNS rebinding TOCTOU: checkDestination sees pubIP (passes), then strictDial's fresh lookup
	// sees 127.0.0.1 -> must be refused at dial time without dialing loopback.
	rebindCalls := 0
	prevLookup := notify.LookupIP
	notify.LookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		if host == "rebind.test" {
			rebindCalls++
			if rebindCalls <= 2 { // 1: create checkDestination, 2: test checkDestination
				return []net.IP{net.ParseIP(pubIP)}, nil
			}
			return []net.IP{net.ParseIP("127.0.0.1")}, nil // 3: strictDial re-resolves -> rebind!
		}
		return prevLookup(ctx, host)
	}
	defer func() { notify.LookupIP = prevLookup }()
	rebindSvc, err := ops.Typed[notify.ServiceOut](w.bob, "notification_service.create", notify.ServiceCreateIn{
		URL: "generic://rebind.test:" + port + "/ok?disabletls=yes", Format: "text",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ops.Call(w.bob, "notification_service.test", &notify.IDIn{ID: rebindSvc.ID})
	if err == nil || !strings.Contains(err.Error(), notify.GenericDeliveryError) {
		t.Fatalf("DNS rebind test err = %v, want GenericDeliveryError", err)
	}
	if rebindCalls < 3 {
		t.Fatalf("expected >= 3 DNS lookups (create + pre-check + dial), got %d", rebindCalls)
	}
	if n.dialedAny("127.") {
		t.Fatal("strict notification dialer connected to loopback after DNS rebinding")
	}
}
