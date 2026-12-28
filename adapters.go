package main

// The Debug Adapters page (feature dap-adapters, the flint in flint-personal): the adapters this
// extension declares, with the version each one says it is, where it comes from, and the newer
// version mason-registry offers (a release at least a week old, registry.go). The page's actions
// ("0 dap-action ACTION ID") turn an adapter off and on (a launch of one that is off is refused)
// and install or update it:
//
//   - Delve: go install into STATE/adapters/bin, which extension.ini's program tries first
//   - js-debug: the GitHub release (its SHA-256 checked) unpacked into STATE/adapters/js-debug,
//     where extension.ini's args start it; a copy in ~/.local/share/flint-js-debug is taken over once
//   - debugpy: pip into the project's virtual environment (.venv or venv)
//   - lldb-dap comes with Xcode's command line tools (LLVM on Linux): shown, not installed here

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flint-editor/extension-protocol/go/flintext"
)

const featureDapAdapters = "dap-adapters"

// featureLspProcesses: flint reads a row's PID LOG_LEN TYPES_LEN; an adapter's row names its
// debugger types, and flint shows the process and log of a session that runs one
const featureLspProcesses = "lsp-processes"

var githubDownload = "https://github.com" // tests point it elsewhere

type adapter struct {
	id, langs, title string
	types            []string // the [debugger.TYPE]s it serves
	mason            string   // its registry package, or ""
}

var adapters = []adapter{
	{id: "delve", langs: "Go", title: "Delve", types: []string{"go"}, mason: "delve"},
	{id: "debugpy", langs: "Python", title: "debugpy", types: []string{"python"}, mason: "debugpy"},
	{id: "js-debug", langs: "JavaScript, TypeScript", title: "js-debug", types: []string{"node", "pwa-node"}, mason: "js-debug-adapter"},
	{id: "lldb-dap", langs: "C, C++, Rust", title: "lldb-dap", types: []string{"c", "rust"}},
}

// adapterRow is a row of dap-adapters, in the order of the protocol's strings; types are the
// [debugger.TYPE]s it serves (sent with lsp-processes)
type adapterRow struct {
	state                                                  string
	id, langs, name, version, latest, source, path, errorT string
	types                                                  string
}

// pages is what the Debug Adapters page needs that the debug type did not keep
type pages struct {
	mu      sync.Mutex
	ext     *flintext.Ext
	state   string
	reg     *registry
	wake    chan struct{}
	busy    map[string]bool
	python  func() string // the project's interpreter (debug.python)
	project func() string
}

func (p *pages) offFile() string { return filepath.Join(p.state, "adapters-off") }

func (p *pages) off() map[string]bool {
	out := map[string]bool{}
	data, _ := os.ReadFile(p.offFile())
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out[l] = true
		}
	}
	return out
}

func (p *pages) setOff(id string, off bool) error {
	set := p.off()
	if off {
		set[id] = true
	} else {
		delete(set, id)
	}
	var ids []string
	for _, a := range adapters {
		if set[a.id] {
			ids = append(ids, a.id)
		}
	}
	return os.WriteFile(p.offFile(), []byte(strings.Join(ids, "\n")+"\n"), 0600)
}

// offFor is the adapter of a debugger type when it is turned off, else nil
func (p *pages) offFor(typ string) *adapter {
	set := p.off()
	for i := range adapters {
		for _, t := range adapters[i].types {
			if t == typ && set[adapters[i].id] {
				return &adapters[i]
			}
		}
	}
	return nil
}

// dir is where the adapters are installed: flint's home's folder of them (~/.flint/adapters, which
// flint names in FLINT_ADAPTERS: shared by every project, kept when the extension is installed
// again), or with an older flint the state folder's
func (p *pages) dir() string {
	if d := os.Getenv("FLINT_ADAPTERS"); d != "" {
		return d
	}
	return filepath.Join(p.state, "adapters")
}

func (p *pages) binDir() string     { return filepath.Join(p.dir(), "bin") }
func (p *pages) jsDebugDir() string { return filepath.Join(p.dir(), "js-debug") }
func (p *pages) debugpyDir() string { return filepath.Join(p.dir(), "debugpy") }

// debugpyAdapter is the adapter's folder (python runs it: "python DIR"), there or not
func (p *pages) debugpyAdapter() string { return filepath.Join(p.debugpyDir(), "debugpy", "adapter") }

// moveIn moves what an earlier version installed in the state folder into dir, once
func (p *pages) moveIn() {
	old := filepath.Join(p.state, "adapters")
	if p.dir() == old {
		return
	}
	for _, name := range []string{"bin", "js-debug"} {
		from, to := filepath.Join(old, name), filepath.Join(p.dir(), name)
		if !exists(from) || exists(to) {
			continue
		}
		os.MkdirAll(p.dir(), 0700)
		if os.Rename(from, to) != nil && copyTree(from, to) == nil {
			os.RemoveAll(from)
		}
	}
}

// marker reads a version file the page wrote next to what it installed (named for rhun before)
func marker(path string) string {
	for _, f := range []string{path, strings.Replace(path, ".flint-version", ".rhun-version", 1)} {
		if data, err := os.ReadFile(f); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	return ""
}

func markerTime(path string) (time.Time, bool) {
	for _, f := range []string{path, strings.Replace(path, ".flint-version", ".rhun-version", 1)} {
		if st, err := os.Stat(f); err == nil {
			return st.ModTime(), true
		}
	}
	return time.Time{}, false
}

// versionIn runs the program and finds the version in all it prints, or "". A program just built
// can be slow to start the first time (macOS checks it), so it has 15 seconds.
func versionIn(path string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, path, args...).CombinedOutput()
	return semverRE.FindString(string(out))
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// delveMarker is the file next to the dlv the page installed that names its version
func (p *pages) delveMarker() string { return filepath.Join(p.binDir(), "dlv.flint-version") }

// installedDelve is the version the page installed when path is that dlv and it has not changed
// since (the marker is no older than it), else ""
func (p *pages) installedDelve(path string) string {
	if path != filepath.Join(p.binDir(), "dlv") {
		return ""
	}
	bin, err := os.Stat(path)
	if err != nil {
		return ""
	}
	mark, ok := markerTime(p.delveMarker())
	if !ok || mark.Before(bin.ModTime()) {
		return ""
	}
	return marker(p.delveMarker())
}

// installing says whether the page is installing or updating that adapter
func (p *pages) installing(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.busy[id]
}

// processes says whether flint reads the rows' process fields and the installing state
func (p *pages) processes() bool { return p.ext != nil && p.ext.Has(featureLspProcesses) }

// delvePath is the dlv flint would start: the page's, else the PATH's, else ~/go/bin's
func (p *pages) delvePath() string {
	if b := filepath.Join(p.binDir(), "dlv"); exists(b) {
		return b
	}
	if b, err := exec.LookPath("dlv"); err == nil {
		return b
	}
	if home, err := os.UserHomeDir(); err == nil {
		if b := filepath.Join(home, "go", "bin", "dlv"); exists(b) {
			return b
		}
	}
	return ""
}

// takeOverJSDebug copies ~/.local/share/flint-js-debug (the old Install js-debug) into the state
// folder once, so the manifest's new path finds it
func (p *pages) takeOverJSDebug() {
	p.moveIn()
	if exists(filepath.Join(p.jsDebugDir(), "js-debug")) {
		return
	}
	home := os.Getenv("FLINT_HOME") // HOME is the state folder; flint-personal names the user's home
	if home == "" {
		return
	}
	old := filepath.Join(home, ".local", "share", "flint-js-debug", "js-debug")
	if !exists(filepath.Join(old, "src", "dapDebugServer.js")) {
		return
	}
	if real, err := filepath.EvalSymlinks(old); err == nil {
		old = real // a link to a checkout of it
	}
	copyTree(old, filepath.Join(p.jsDebugDir(), "js-debug"))
}

func copyTree(from, to string) error {
	return filepath.Walk(from, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, path)
		dest := filepath.Join(to, rel)
		switch {
		case info.IsDir():
			return os.MkdirAll(dest, 0755)
		case info.Mode()&os.ModeSymlink != 0:
			return nil
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(dest, data, info.Mode().Perm()|0600)
		}
	})
}

// rows is the list as it stands
func (p *pages) rows() []adapterRow {
	off := p.off()
	var out []adapterRow
	for _, a := range adapters {
		r := adapterRow{state: "idle", id: a.id, langs: a.langs, name: a.title, types: strings.Join(a.types, " ")}
		var pkg *masonPackage
		if p.reg != nil && a.mason != "" {
			pkg = p.reg.named(a.mason)
		}
		if pkg != nil {
			r.source = pkg.sourceText()
		}
		switch a.id {
		case "delve":
			r.name = "dlv"
			if r.path = p.delvePath(); r.path != "" {
				if v := installedHere(p.state, r.path); v != "" {
					r.version = v
				} else if v := p.installedDelve(r.path); v != "" {
					r.version = v
				} else {
					r.version = versionIn(r.path, "version")
				}
			} else {
				r.state, r.errorT = "missing", "dlv is not installed"
			}
		case "debugpy":
			// flint's own copy, which the project's python runs: nothing is installed in the project
			if !exists(filepath.Join(p.debugpyAdapter(), "__main__.py")) {
				r.state, r.errorT = "missing", "debugpy is not installed"
				break
			}
			r.path = p.python() + " " + p.debugpyAdapter()
			r.version = marker(filepath.Join(p.debugpyDir(), ".flint-version"))
		case "js-debug":
			p.takeOverJSDebug()
			server := filepath.Join(p.jsDebugDir(), "js-debug", "src", "dapDebugServer.js")
			if !exists(server) {
				r.state, r.errorT = "missing", "js-debug is not installed"
				break
			}
			r.path, r.version = server, p.jsDebugVersion()
			if _, err := exec.LookPath("node"); err != nil {
				r.state, r.errorT = "failed", "node is not on the PATH"
			}
		case "lldb-dap":
			r.source = "Xcode command line tools"
			if runtime.GOOS != "darwin" {
				r.source = "LLVM"
			}
			var path string
			if runtime.GOOS == "darwin" {
				if o, err := exec.Command("xcrun", "-f", "lldb-dap").Output(); err == nil {
					path = strings.TrimSpace(string(o))
				}
			} else if b, err := exec.LookPath("lldb-dap"); err == nil {
				path = b
			}
			if path == "" {
				r.state, r.errorT = "missing", "lldb-dap is not installed (xcode-select --install)"
			} else {
				r.path, r.version = path, versionIn(path, "--version")
			}
		}
		if pkg != nil {
			latest := pkg.version()
			unknown := r.version == "" && r.path != "" // a copy of js-debug no one wrote the version of
			if newerVersion(r.version, latest) || (r.state == "missing" && latest != "") || unknown {
				r.latest = latest
			}
		}
		if off[a.id] {
			r.state, r.errorT = "off", ""
		}
		if p.processes() && p.installing(a.id) {
			r.state, r.errorT = "installing", ""
		}
		if r.state == "missing" && pkg != nil {
			continue // not here, and Browse installs it: not a row of Installed
		}
		out = append(out, r)
	}
	return out
}

// encodeAdapterRows is the body of dap-adapters; with processes (flint agreed lsp-processes) each
// row goes on with "0 0 TYPES_LEN" and its types: flint knows the adapters' processes and logs itself
func encodeAdapterRows(rows []adapterRow, processes bool) []byte {
	var b bytes.Buffer
	b.WriteString(strconv.Itoa(len(rows)) + "\n")
	for _, r := range rows {
		fields := []string{r.id, r.langs, r.name, r.version, r.latest, r.source, r.path, r.errorT}
		b.WriteString(r.state)
		for i, f := range fields {
			fields[i] = oneLine(f)
			b.WriteString(" " + strconv.Itoa(len(fields[i])))
		}
		if processes {
			types := oneLine(r.types)
			b.WriteString(" 0 0 " + strconv.Itoa(len(types)))
			fields = append(fields, "", types)
		}
		b.WriteByte('\n')
		for _, f := range fields {
			b.WriteString(f)
		}
	}
	return b.Bytes()
}

// catalog is the adapters the registry can install: installed when the row has a version
func (p *pages) catalog(rows []adapterRow) []byte {
	if p.reg == nil {
		return nil
	}
	have := map[string]bool{}
	for _, r := range rows {
		have[r.id] = r.version != ""
	}
	var b bytes.Buffer
	var n int
	var entries bytes.Buffer
	for _, a := range adapters {
		pkg := p.reg.named(a.mason)
		if a.mason == "" || pkg == nil {
			continue
		}
		state := "available"
		if have[a.id] {
			state = "installed"
		}
		// named as its row is: the page finds the row of an entry that is being installed by it
		fields := []string{a.id, pkg.Description, a.langs, pkg.sourceText(), pkg.version(), ""}
		entries.WriteString(state)
		for i, f := range fields {
			fields[i] = oneLine(f)
			entries.WriteString(" " + strconv.Itoa(len(fields[i])))
		}
		entries.WriteByte('\n')
		for _, f := range fields {
			entries.WriteString(f)
		}
		n++
	}
	if n == 0 {
		return nil
	}
	tag := "mason-registry"
	if data, _ := os.ReadFile(filepath.Join(p.state, registryFile+".release")); len(data) > 0 {
		tag += " " + strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	}
	b.WriteString(strconv.Itoa(n) + " " + strconv.Itoa(len(tag)) + "\n" + tag)
	b.Write(entries.Bytes())
	return b.Bytes()
}

// oneLine keeps a field to one line of at most 4096 bytes
func oneLine(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(s)
	if len(s) > 4096 {
		s = s[:4096]
	}
	return s
}

func (p *pages) changed() {
	if p.wake == nil {
		return
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// start sends the list and the catalog at once, after changes, and every two minutes (an adapter
// installed by hand shows up)
func (p *pages) start() {
	if p.ext == nil || !p.ext.Has(featureDapAdapters) {
		return
	}
	p.reg = &registry{}
	p.wake = make(chan struct{}, 1)
	startRegistry(p.reg, p.state, p.changed)
	go func() {
		var last, lastCat []byte
		tick := time.NewTicker(2 * time.Minute)
		for {
			rows := p.rows()
			if body := encodeAdapterRows(rows, p.ext.Has(featureLspProcesses)); !bytes.Equal(body, last) {
				if _, err := p.ext.Request("dap-adapters", body, strconv.Itoa(len(body))); err == nil {
					last = body
				}
			}
			if cat := p.catalog(rows); cat != nil && !bytes.Equal(cat, lastCat) {
				if _, err := p.ext.Request("dap-catalog", cat, strconv.Itoa(len(cat))); err == nil {
					lastCat = cat
				}
			}
			select {
			case <-p.wake:
				time.Sleep(150 * time.Millisecond)
			case <-tick.C:
			}
		}
	}()
	p.changed()
}

// event takes "0 dap-action ACTION ID"
func (p *pages) event(ev flintext.Event) bool {
	if ev.Name != "dap-action" {
		return false
	}
	if len(ev.Args) >= 2 {
		go p.action(ev.Args[0], ev.Args[1])
	}
	return true
}

func (p *pages) adapterFor(id string) *adapter {
	for i := range adapters {
		if adapters[i].id == id || (adapters[i].mason != "" && adapters[i].mason == id) {
			return &adapters[i]
		}
	}
	return nil
}

func (p *pages) action(action, id string) {
	a := p.adapterFor(id)
	if a == nil {
		return
	}
	defer p.changed()
	switch action {
	case "disable", "enable":
		if err := p.setOff(a.id, action == "disable"); err != nil {
			p.ext.Toast("Cannot change " + a.title + ": " + err.Error())
			return
		}
		word := "on"
		if action == "disable" {
			word = "off: its launches are refused"
		}
		p.ext.Toast(a.title + " turned " + word)
	case "restart":
		p.ext.Toast(a.title + " starts anew with each debug session")
	case "log":
		p.ext.Toast("An adapter's messages are in the Debug Console of its session, and on its page while it runs")
	case "update", "install":
		p.install(a)
	}
}

func (p *pages) install(a *adapter) {
	if a.mason == "" {
		p.ext.Toast(a.title + " comes with Xcode's command line tools: run xcode-select --install")
		return
	}
	if p.reg == nil { // a flint with no Debug Adapters page: the registry was never read
		p.ext.Toast(a.title + " is installed from the Debug Adapters page, which this flint does not have")
		return
	}
	// asked for as a run found the adapter missing, the extension may have just started: the
	// registry is read within moments
	pkg := p.reg.named(a.mason)
	for i := 0; pkg == nil && i < 40; i++ {
		time.Sleep(500 * time.Millisecond)
		pkg = p.reg.named(a.mason)
	}
	if pkg == nil {
		p.ext.Toast("mason-registry has no " + a.mason + " yet")
		return
	}
	pu, ok := parsePurl(pkg.Source.ID)
	if !ok {
		return
	}
	p.mu.Lock()
	if p.busy == nil {
		p.busy = map[string]bool{}
	}
	if p.busy[a.id] {
		p.mu.Unlock()
		return
	}
	p.busy[a.id] = true
	p.mu.Unlock()
	p.changed() // the row says installing; the action's own changed sends it again when it is done
	defer func() { p.mu.Lock(); delete(p.busy, a.id); p.mu.Unlock() }()
	if p.ext.Has(flintext.FeatureProgress) {
		if pr, err := p.ext.Progress("status", false, "Installing "+a.title+" "+pu.version); err == nil {
			defer p.ext.ProgressEnd(pr)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	var err error
	switch a.id {
	case "delve":
		mod := pu.path
		if pu.subpath != "" {
			mod += "/" + pu.subpath
		}
		os.MkdirAll(p.binDir(), 0700)
		err = runTool(ctx, []string{"GOBIN=" + p.binDir()}, "go", "install", mod+"@"+pu.version)
		if err == nil {
			// the version is known: the page need not ask the new dlv (slow on its first start)
			os.WriteFile(p.delveMarker(), []byte(pu.version+"\n"), 0600)
		}
	case "debugpy":
		err = p.installDebugpy(pu.version)
	case "js-debug":
		err = p.installJSDebug(pkg, pu)
	}
	if err != nil {
		p.ext.Toast("Installing " + a.title + " failed: " + err.Error())
		p.ext.Logf("installing %s %s: %v", a.id, pu.version, err) // the log keeps what the toast said
		return
	}
	p.ext.Toast(fmt.Sprintf("%s %s installed", a.title, pu.version))
}

var pypi = "https://pypi.org" // tests point it elsewhere

// installDebugpy unpacks debugpy's wheel for any python from PyPI into a fresh folder and puts it in
// place of the old one. No python runs: the project's interpreter only starts the adapter later.
func (p *pages) installDebugpy(version string) error {
	client := &http.Client{Timeout: 10 * time.Minute}
	meta, err := download(client, pypi+"/pypi/debugpy/"+version+"/json", 8<<20)
	if err != nil {
		return err
	}
	var info struct {
		Urls []struct {
			Filename, URL string
			Digests       struct{ Sha256 string }
		}
	}
	if err := json.Unmarshal(meta, &info); err != nil {
		return errors.New("PyPI's answer cannot be read")
	}
	for _, u := range info.Urls {
		if !strings.HasSuffix(u.Filename, "-none-any.whl") {
			continue
		}
		data, err := download(client, u.URL, assetLimit)
		if err != nil {
			return err
		}
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != u.Digests.Sha256 {
			return fmt.Errorf("%s does not match the SHA-256 PyPI lists for it", u.Filename)
		}
		fresh := p.debugpyDir() + ".new"
		os.RemoveAll(fresh)
		if err := unpack(data, "debugpy.zip", fresh, ""); err != nil {
			return err
		}
		if !exists(filepath.Join(fresh, "debugpy", "adapter", "__main__.py")) {
			os.RemoveAll(fresh)
			return errors.New("the wheel has no debugpy/adapter")
		}
		os.WriteFile(filepath.Join(fresh, ".flint-version"), []byte(version+"\n"), 0644)
		os.RemoveAll(p.debugpyDir())
		return os.Rename(fresh, p.debugpyDir())
	}
	return errors.New("PyPI has no wheel of debugpy " + version + " for any python")
}

// jsDebugVersion is the version the page installed (.flint-version), else package.json's, else ""
func (p *pages) jsDebugVersion() string {
	dir := filepath.Join(p.jsDebugDir(), "js-debug")
	if v := marker(filepath.Join(dir, ".flint-version")); v != "" {
		return v
	}
	var meta struct {
		Version string `json:"version"`
	}
	if data, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil && json.Unmarshal(data, &meta) == nil && meta.Version != "" {
		return "v" + strings.TrimPrefix(meta.Version, "v")
	}
	return ""
}

// installJSDebug unpacks the release into a fresh folder and puts it in place of the old one
func (p *pages) installJSDebug(pkg *masonPackage, pu purl) error {
	var a masonAsset
	if err := json.Unmarshal(pkg.Source.Asset, &a); err != nil || a.File == "" {
		return errors.New("the registry names no file to download")
	}
	file := templ(a.File, pu.version, a)
	client := &http.Client{Timeout: 10 * time.Minute}
	data, err := download(client, githubDownload+"/"+pu.path+"/releases/download/"+pu.version+"/"+file, assetLimit)
	if err != nil {
		return err
	}
	if digest := releaseDigest(client, pu.path, pu.version, file); digest != "" {
		if err := checkDigest(data, digest); err != nil {
			return fmt.Errorf("%s does not match the SHA-256 GitHub lists for it", file)
		}
	}
	fresh := p.jsDebugDir() + ".new"
	os.RemoveAll(fresh)
	if err := unpack(data, file, fresh, "js-debug"); err != nil {
		return err
	}
	if !exists(filepath.Join(fresh, "js-debug", "src", "dapDebugServer.js")) {
		os.RemoveAll(fresh)
		return errors.New("the release has no js-debug/src/dapDebugServer.js")
	}
	os.WriteFile(filepath.Join(fresh, "js-debug", ".flint-version"), []byte(pu.version+"\n"), 0644)
	os.RemoveAll(p.jsDebugDir())
	return os.Rename(fresh, p.jsDebugDir())
}
