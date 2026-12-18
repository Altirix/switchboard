package portal

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the hosts that the owner adds in the portal (docs/design.md, section 12.7). They are user data, as
// projects are, kept in hosts.json in the state folder. hosts.json names each host's token file, but never holds a
// token: the token files are in portal.hostTokenDir. The peers of the Nix config stay read-only.

// hostBook holds the hub's peers. Readers take the map without a lock. A change makes a new map, writes hosts.json
// and then swaps the map, so a reader sees all of a change or none of it.
type hostBook struct {
	// open is true when the owner may add hosts: the portal is not a peer, or Nix gives it peers too.
	open bool
	// path is hosts.json, and tokenDir the folder of the token files.
	path     string
	tokenDir string
	peers    atomic.Pointer[map[string]*peer]
	// mu keeps one change at a time, from the read of the map to its swap.
	mu sync.Mutex
	// wake tells RunPeers to read the peers now, after a change.
	wake chan struct{}
}

// maxToken limits a token, which the hub sends in a header.
const maxToken = 4096

var (
	errNoHost     = errors.New("no such host")
	errHostExists = errors.New("a host with this name exists")
	errHostNix    = errors.New("the host is managed by Nix: change it in portal.peers")
)

// HostEntry is a host as the hosts API gives it. It never holds the token.
type HostEntry struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	// Managed is "nix" for a peer of the Nix config, and "portal" for a host added in the portal.
	Managed string `json:"managed"`
	// TokenFile is the name of the token file of a host added in the portal.
	TokenFile string `json:"tokenFile,omitempty"`
}

// HostChange is the body of an add or a replace. On a replace, an empty URL or token file keeps the old one.
type HostChange struct {
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
	// TokenFile is the name of the host's token file in portal.hostTokenDir.
	TokenFile string `json:"tokenFile,omitempty"`
}

// hostsFile is hosts.json. Version 1 held each token. Version 2 names a token file instead.
type hostsFile struct {
	Version int         `json:"version"`
	Hosts   []savedHost `json:"hosts"`
}

// hostsVersion is the version of hosts.json that this gateway writes.
const hostsVersion = 2

type savedHost struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	TokenFile string `json:"tokenFile,omitempty"`
	// Token is the token of version 1. A load moves it to a token file.
	Token string `json:"token,omitempty"`
}

func hostsPath(stateDir string) string { return filepath.Join(stateDir, "hosts.json") }

// loadHosts adds the saved hosts to peers. A saved host that the config now refuses, such as one with the name of a
// Nix peer, is left out with a warning: Nix wins. The next change writes the file without it. A host of version 1
// has its token in hosts.json: the load moves the token to a token file, and writes hosts.json again without it.
// A token file that is missing or bad does not stop the load: the Hosts page shows the problem.
func (p *Portal) loadHosts(peers map[string]*peer) error {
	b, err := os.ReadFile(p.hosts.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("portal hosts: %w", err)
	}
	var f hostsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return fmt.Errorf("portal hosts: %s: %w", p.hosts.path, err)
	}
	if f.Version > hostsVersion {
		return fmt.Errorf("portal hosts: %s has version %d, and this gateway reads up to %d", p.hosts.path, f.Version, hostsVersion)
	}
	moved := false
	for _, h := range f.Hosts {
		if h.Token != "" && h.TokenFile == "" {
			h.TokenFile = h.Name
		}
		if err := p.checkHost(h.Name, h.URL, h.TokenFile, peers); err != nil {
			p.opt.Log.Warn("portal host left out", "host", h.Name, "error", err.Error())
			continue
		}
		if h.Token != "" {
			if err := p.moveToken(h.Name, h.TokenFile, h.Token); err != nil {
				return err
			}
			moved = true
		}
		peers[h.Name] = p.newPeer(h.Name, h.URL, h.TokenFile, nil)
	}
	if moved {
		return p.saveHosts(peers)
	}
	return nil
}

// moveToken writes the token of a host of version 1 to its token file, with mode 0600. A file that is there
// already must hold the same token, as after a load that stopped part way.
func (p *Portal) moveToken(host, name, token string) error {
	b, err := checkToken([]byte(token))
	if err == nil {
		err = writeTokenFile(p.hosts.tokenDir, name, b)
	}
	if err != nil {
		return fmt.Errorf("portal hosts: move the token of host %s to a file: %s", host, problemText(err))
	}
	p.opt.Log.Info("portal host token moved to a file", "host", host, "file", filepath.Join(p.hosts.tokenDir, name))
	return nil
}

// saveHosts writes the hosts added in the portal to hosts.json, in one step and with mode 0600.
func (p *Portal) saveHosts(peers map[string]*peer) error {
	f := hostsFile{Version: hostsVersion, Hosts: []savedHost{}}
	for _, name := range slices.Sorted(maps.Keys(peers)) {
		if pe := peers[name]; !pe.nix {
			f.Hosts = append(f.Hosts, savedHost{Name: name, URL: pe.base.String(), TokenFile: pe.tokenFile})
		}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.hosts.path), 0o700); err != nil {
		return err
	}
	// WriteFileAtomic makes its file with os.CreateTemp, so the mode is 0600 and the gateway's user owns it.
	return gateway.WriteFileAtomic(p.hosts.path, append(b, '\n'))
}

// checkHost checks a host that the owner adds: its name against the hub's and the Nix peers', its address, and the
// name of its token file. It does not read the token file.
func (p *Portal) checkHost(name, rawURL, tokenFile string, peers map[string]*peer) error {
	if err := gateway.CheckPeerName(name, p.cfg.Host); err != nil {
		return badRequest("host %q: %s", name, err.Error())
	}
	if pe, ok := peers[name]; ok {
		if pe.nix {
			return errHostNix
		}
		return errHostExists
	}
	if err := gateway.CheckPeerURL(rawURL); err != nil {
		return badRequest("host %s: %s", name, err.Error())
	}
	return checkTokenName(tokenFile)
}

// changeHosts runs one change of the hosts. change gets a copy of the map to edit. The new map is saved, then made
// live, so a failed write changes nothing.
func (p *Portal) changeHosts(change func(map[string]*peer) error) error {
	p.hosts.mu.Lock()
	defer p.hosts.mu.Unlock()
	peers := maps.Clone(p.peers())
	if err := change(peers); err != nil {
		return err
	}
	if err := p.saveHosts(peers); err != nil {
		return err
	}
	p.hosts.peers.Store(&peers)
	select {
	case p.hosts.wake <- struct{}{}:
	default:
	}
	return nil
}

// dataPeer gives the peer of a host that the owner added, or an error for a Nix peer or no peer.
func dataPeer(peers map[string]*peer, name string) (*peer, error) {
	pe, ok := peers[name]
	switch {
	case !ok:
		return nil, errNoHost
	case pe.nix:
		return nil, errHostNix
	}
	return pe, nil
}

func entryOf(pe *peer) HostEntry {
	e := HostEntry{Name: pe.name, URL: pe.base.String(), Managed: "portal", TokenFile: pe.tokenFile}
	if pe.nix {
		e.Managed = "nix"
	}
	return e
}

func (p *Portal) addHost(r *http.Request, c HostChange) (HostEntry, error) {
	var added *peer
	err := p.changeHosts(func(peers map[string]*peer) error {
		err := p.checkHost(c.Name, c.URL, c.TokenFile, peers)
		if err == nil {
			_, err = readTokenFile(p.hosts.tokenDir, c.TokenFile)
		}
		if err == nil {
			added = p.newPeer(c.Name, c.URL, c.TokenFile, nil)
			peers[c.Name] = added
		}
		return err
	})
	err = p.record(r, gateway.AuditEntry{Action: "host.create", Target: c.Name}, "refused", err)
	if err != nil {
		return HostEntry{}, err
	}
	return entryOf(added), nil
}

// replaceHost changes the address or the token file of a host that the owner added. An empty field keeps the old
// value. The token file must be good, also when it is the old one.
func (p *Portal) replaceHost(r *http.Request, name string, c HostChange) (HostEntry, error) {
	var changed *peer
	var what []string
	err := p.changeHosts(func(peers map[string]*peer) error {
		old, err := dataPeer(peers, name)
		if err != nil {
			return err
		}
		if c.URL == "" && c.TokenFile == "" {
			return badRequest("give a new url, a new token file, or both")
		}
		rawURL, tokenFile := cmp.Or(c.URL, old.base.String()), cmp.Or(c.TokenFile, old.tokenFile)
		if err := gateway.CheckPeerURL(rawURL); err != nil {
			return badRequest("host %s: %s", name, err.Error())
		}
		if err := checkTokenName(tokenFile); err != nil {
			return err
		}
		if _, err := readTokenFile(p.hosts.tokenDir, tokenFile); err != nil {
			return err
		}
		if rawURL != old.base.String() {
			what = append(what, "new url")
		}
		if tokenFile != old.tokenFile {
			what = append(what, "new token file")
		}
		changed = p.newPeer(name, rawURL, tokenFile, nil)
		peers[name] = changed
		return nil
	})
	err = p.record(r, gateway.AuditEntry{Action: "host.replace", Target: name, Detail: strings.Join(what, ", ")}, "refused", err)
	if err != nil {
		return HostEntry{}, err
	}
	return entryOf(changed), nil
}

func (p *Portal) removeHost(r *http.Request, name string) error {
	err := p.changeHosts(func(peers map[string]*peer) error {
		if _, err := dataPeer(peers, name); err != nil {
			return err
		}
		delete(peers, name)
		return nil
	})
	return p.record(r, gateway.AuditEntry{Action: "host.remove", Target: name}, "refused", err)
}

// hostStatus is the HTTP status of a hosts error.
func hostStatus(err error) int {
	switch {
	case errors.Is(err, errNoHost):
		return http.StatusNotFound
	case errors.Is(err, errHostExists), errors.Is(err, errHostNix):
		return http.StatusConflict
	}
	return statusOf(err)
}

func hostAnswer(w http.ResponseWriter, status int, v any, err error) {
	switch {
	case err != nil:
		writeJSON(w, hostStatus(err), map[string]string{"error": err.Error()})
	case v == nil:
		w.WriteHeader(status)
	default:
		writeJSON(w, status, v)
	}
}

func (p *Portal) apiHosts(w http.ResponseWriter, _ *http.Request) {
	peers := p.peers()
	out := make([]HostEntry, 0, len(peers))
	for _, name := range slices.Sorted(maps.Keys(peers)) {
		out = append(out, entryOf(peers[name]))
	}
	writeJSON(w, http.StatusOK, out)
}

func (p *Portal) apiAddHost(w http.ResponseWriter, r *http.Request) {
	var c HostChange
	err := decodeJSON(w, r, "host", &c)
	var added HostEntry
	if err == nil {
		added, err = p.addHost(r, c)
	}
	hostAnswer(w, http.StatusCreated, added, err)
}

func (p *Portal) apiReplaceHost(w http.ResponseWriter, r *http.Request) {
	var c HostChange
	err := decodeJSON(w, r, "host", &c)
	var changed HostEntry
	if err == nil {
		changed, err = p.replaceHost(r, r.PathValue("host"), c)
	}
	hostAnswer(w, http.StatusOK, changed, err)
}

func (p *Portal) apiRemoveHost(w http.ResponseWriter, r *http.Request) {
	hostAnswer(w, http.StatusNoContent, nil, p.removeHost(r, r.PathValue("host")))
}

// hostForm is what the Hosts page's forms show again after a problem. It names the token file, never a token.
type hostForm struct {
	// Host is the host of a replace, or empty for an add.
	Host, Name, URL, TokenFile, Problem string
}

func (p *Portal) hostsPage(w http.ResponseWriter, r *http.Request) {
	p.renderHosts(w, r, http.StatusOK, hostForm{})
}

func (p *Portal) renderHosts(w http.ResponseWriter, r *http.Request, status int, form hostForm) {
	p.render(w, r, status, "hosts", "Hosts", "hosts", map[string]any{
		"Rows": p.hostRows(), "Every": peerEvery, "Version": cmp.Or(p.opt.Version, "dev"), "Form": form,
		"TokenDir": p.hosts.tokenDir,
	})
}

// problemText is an error's text for a page, without its "bad request" start.
func problemText(err error) string {
	return strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")
}

func (p *Portal) createHost(w http.ResponseWriter, r *http.Request) {
	c := HostChange{
		Name: strings.TrimSpace(r.PostFormValue("name")), URL: strings.TrimSpace(r.PostFormValue("url")),
		TokenFile: strings.TrimSpace(r.PostFormValue("tokenFile")),
	}
	if _, err := p.addHost(r, c); err != nil {
		p.renderHosts(w, r, hostStatus(err), hostForm{Name: c.Name, URL: c.URL, TokenFile: c.TokenFile, Problem: problemText(err)})
		return
	}
	p.redirect(w, r, "/hosts", "host-added")
}

func (p *Portal) changeHost(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("host")
	c := HostChange{URL: strings.TrimSpace(r.PostFormValue("url")), TokenFile: strings.TrimSpace(r.PostFormValue("tokenFile"))}
	_, err := p.replaceHost(r, name, c)
	switch {
	case errors.Is(err, errNoHost):
		p.redirect(w, r, "/hosts", "not-found")
	case err != nil:
		p.renderHosts(w, r, hostStatus(err), hostForm{Host: name, URL: c.URL, TokenFile: c.TokenFile, Problem: problemText(err)})
	default:
		p.redirect(w, r, "/hosts", "host-replaced")
	}
}

func (p *Portal) dropHost(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("host")
	if r.PostFormValue("confirm") != name {
		p.redirect(w, r, "/hosts", "name-mismatch")
		return
	}
	err := p.removeHost(r, name)
	switch {
	case errors.Is(err, errNoHost):
		p.redirect(w, r, "/hosts", "not-found")
	case err != nil:
		p.redirect(w, r, "/hosts", "refused")
	default:
		p.redirect(w, r, "/hosts", "host-removed")
	}
}

func (p *Portal) hostRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /hosts", p.hostsPage)
	m.HandleFunc("POST /hosts", p.createHost)
	m.HandleFunc("POST /hosts/{host}", p.changeHost)
	m.HandleFunc("POST /hosts/{host}/remove", p.dropHost)
	m.HandleFunc("GET /api/v1/hosts", p.apiHosts)
	m.HandleFunc("POST /api/v1/hosts", p.apiAddHost)
	m.HandleFunc("PUT /api/v1/hosts/{host}", p.apiReplaceHost)
	m.HandleFunc("DELETE /api/v1/hosts/{host}", p.apiRemoveHost)
}
