package portal

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

func TestAPeersPageCanChangeNothingOnAnotherHost(t *testing.T) {
	t.Parallel()
	// The peer rea says that its page is the hub's own drain page.
	hub := fakePeerHub(t, hostileAnswer(pageType,
		`{"status":200,"name":"drain","title":"x","host":"local","data":{"sessions":[]}}`))

	page := hub.get("/rea/drain", http.StatusOK)

	if strings.Contains(page, `action="/local/`) || !strings.Contains(page, `action="/rea/drain"`) {
		t.Error("the peer's page has a form for the hub's host")
	}
	form := url.Values{"csrf": {formToken.FindString(page)}, "confirm": {"local"}}
	resp := hub.do(http.MethodPost, "/local/drain", strings.NewReader(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": hub.web.URL})
	if resp.StatusCode != http.StatusForbidden || hub.srv.Drained("").Draining {
		t.Errorf("a change of the hub's host with the token of the peer's page = %d, want 403", resp.StatusCode)
	}
}

func TestAPeersPageCanChangeNothingOnAnotherPeer(t *testing.T) {
	t.Parallel()
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		token := hubToken(t, "a-hub-token-of-enough-characters")
		c.Peers = map[string]gateway.PortalPeer{
			"rea": {URL: "http://127.0.0.1:9", TokenFile: token}, "lab": {URL: "http://127.0.0.1:9", TokenFile: token},
		}
	})
	form := url.Values{"csrf": {hub.portal.peerToken(hub.user, hub.portal.peers()["rea"])}}
	for path, want := range map[string]int{"/lab/drain": http.StatusForbidden, "/rea/drain": http.StatusBadGateway} {
		resp := hub.do(http.MethodPost, path, strings.NewReader(form.Encode()),
			map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": hub.web.URL})
		if resp.StatusCode != want {
			t.Errorf("POST %s with the token of rea's pages = %d, want %d", path, resp.StatusCode, want)
		}
	}
}
