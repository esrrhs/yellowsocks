//go:build darwin

package guiapp

import (
	"encoding/base64"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Process attribution on macOS is built on lsof's socket-to-process table.
// There is no public, unprivileged equivalent of the Windows TCP table owner
// lookup that also names processes; lsof reads the same kernel data and is
// present on every macOS install.
//
// The table is fetched at most once every few seconds, because the connections
// page polls once a second and the retry loop every two: running lsof per
// lookup would cost far more than the answer is worth.
type processResolver struct {
	tunActive func() bool

	mu      sync.Mutex
	clients map[string]procIdentity
	remotes map[string]procIdentity
	fetched time.Time
	// per-pid and per-bundle caches survive table refreshes: an app keeps its
	// icon for the whole session.
	pids    map[int]procIdentity
	bundles map[string]string // bundle path -> data URL ("" = none)
}

type procIdentity struct {
	name string
	icon string
}

func newProcessResolver(tcpListenPorts []string, tunActive func() bool) *processResolver {
	return &processResolver{
		tunActive: tunActive,
		pids:      map[int]procIdentity{},
		bundles:   map[string]string{},
	}
}

func (*processResolver) UpdateListenPorts([]string) {}

func (r *processResolver) FindProcess(srcIP net.IP, srcPort int, dstHost string, dstPort int) (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.fetched) > 3*time.Second {
		r.fetched = time.Now()
		r.refreshLocked()
	}
	// TUN path: the engine only sees tun2socks' loopback client, but the
	// original app's socket is still in the table with the literal address the
	// client dialled (a fake-IP or a real IP) as its remote end. Match that
	// first, exactly like the Windows resolver does.
	if host := strings.Trim(dstHost, "[]"); host != "" && net.ParseIP(host) != nil {
		key := "R" + net.JoinHostPort(host, strconv.Itoa(dstPort))
		if id, ok := r.remotes[key]; ok {
			return id.name, id.icon
		}
	}
	// System-proxy path: the client socket itself (loopback) is the app.
	if srcIP == nil || srcPort == 0 {
		return "", ""
	}
	id := r.clients[net.JoinHostPort(srcIP.String(), strconv.Itoa(srcPort))]
	return id.name, id.icon
}

// refreshLocked rebuilds the local-endpoint → process table from lsof. Field
// output (-F) is one record per line: p<pid>, c<command>, n<local>-><remote>.
func (r *processResolver) refreshLocked() {
	out, err := exec.Command("lsof", "-nP", "-iTCP", "-sTCP:ESTABLISHED", "-Fpcn").Output()
	if err != nil {
		return
	}
	type endpoint struct {
		pid  int
		name string
	}
	localTable := make(map[string]endpoint)
	remoteTable := make(map[string]endpoint)
	pid, command := 0, ""
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			pid, _ = strconv.Atoi(line[1:])
			command = ""
		case 'c':
			command = line[1:]
		case 'n':
			endpoints := line[1:]
			i := strings.Index(endpoints, "->")
			if i <= 0 || command == "" || pid == 0 {
				continue
			}
			ep := endpoint{pid: pid, name: command}
			local := endpoints[:i]
			remote := endpoints[i+2:]
			// lsof renders IPv6 endpoints as [addr]:port; net.JoinHostPort
			// produces the same shape, so the keys match FindProcess.
			localTable[local] = ep
			if remote != "" && !strings.HasPrefix(remote, "*") {
				remoteTable[remote] = ep
			}
		}
	}
	resolve := func(ep endpoint) procIdentity {
		if id, ok := r.pids[ep.pid]; ok {
			return id
		}
		id := procIdentity{name: ep.name}
		if bundle := appBundlePath(executablePath(ep.pid)); bundle != "" {
			id.icon = r.bundleIconLocked(bundle)
		}
		r.pids[ep.pid] = id
		return id
	}
	clients := make(map[string]procIdentity, len(localTable))
	for local, ep := range localTable {
		clients[local] = resolve(ep)
	}
	remotes := make(map[string]procIdentity, len(remoteTable))
	for remote, ep := range remoteTable {
		remotes["R"+remote] = resolve(ep)
	}
	r.clients = clients
	r.remotes = remotes
}

// executablePath asks ps for the full binary path. GUI apps report
// /Applications/Foo.app/Contents/MacOS/foo, which is what lets us find their
// bundle.
func executablePath(pid int) string {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func appBundlePath(exe string) string {
	for p := exe; p != "/" && p != "."; p = filepath.Dir(p) {
		if strings.HasSuffix(p, ".app") {
			return p
		}
	}
	return ""
}

// bundleIconLocked renders the bundle's .icns as a 32px PNG data URL. sips is
// part of the base system, and the result is cached per bundle, so a page full
// of connections pays this cost once per application.
func (r *processResolver) bundleIconLocked(bundle string) string {
	if icon, ok := r.bundles[bundle]; ok {
		return icon
	}
	r.bundles[bundle] = ""
	matches, _ := filepath.Glob(filepath.Join(bundle, "Contents", "Resources", "*.icns"))
	if len(matches) == 0 {
		return ""
	}
	tmp, err := os.CreateTemp("", "ys-icon-*.png")
	if err != nil {
		return ""
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := exec.Command("sips", "-s", "format", "png", "-z", "32", "32", matches[0], "--out", tmpPath).Run(); err != nil {
		return ""
	}
	data, err := os.ReadFile(tmpPath)
	if err != nil || len(data) == 0 {
		return ""
	}
	icon := "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
	r.bundles[bundle] = icon
	return icon
}
