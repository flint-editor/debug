package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flint-editor/extension-protocol/go/flintext"
)

func wheel(t *testing.T) []byte {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, name := range []string{"debugpy/__init__.py", "debugpy/adapter/__main__.py", "debugpy-1.8.22.dist-info/METADATA"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("# " + name + "\n"))
	}
	zw.Close()
	return b.Bytes()
}

func TestDebugpyIsUnpackedFromItsWheelIntoTheSharedFolder(t *testing.T) {
	data := wheel(t)
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pypi/debugpy/1.8.22/json":
			fmt.Fprintf(w, `{"urls":[{"filename":"debugpy-1.8.22-cp312-cp312-macosx_14_0_universal2.whl","url":"%s/no","digests":{"sha256":"x"}},
				{"filename":"debugpy-1.8.22-py2.py3-none-any.whl","url":"%s/whl","digests":{"sha256":"%s"}}]}`, srv.URL, srv.URL, digest)
		case "/whl":
			w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := pypi
	pypi = srv.URL
	defer func() { pypi = old }()

	shared := filepath.Join(t.TempDir(), "adapters")
	t.Setenv("FLINT_ADAPTERS", shared)
	p := &pages{state: t.TempDir(), python: func() string { return "/proj/.venv/bin/python" }}
	row := func() adapterRow {
		for _, r := range p.rows() {
			if r.id == "debugpy" {
				return r
			}
		}
		t.Fatal("no debugpy row")
		return adapterRow{}
	}
	if r := row(); r.state != "missing" {
		t.Fatalf("before: %+v", r)
	}
	if err := p.installDebugpy("1.8.22"); err != nil {
		t.Fatal(err)
	}
	r := row()
	if r.state != "idle" || r.version != "1.8.22" || r.path != "/proj/.venv/bin/python "+filepath.Join(shared, "debugpy", "debugpy", "adapter") {
		t.Fatalf("after: %+v", r)
	}
	// a wheel that is not the one PyPI lists is refused, and the old copy stays
	data = append(data, 'x')
	if err := p.installDebugpy("1.8.22"); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("%v", err)
	}
	if row().version != "1.8.22" {
		t.Fatal("the old copy is gone")
	}
}

func TestWhatTheStateFolderHeldMovesToTheSharedFolder(t *testing.T) {
	state, shared := t.TempDir(), filepath.Join(t.TempDir(), "adapters")
	os.MkdirAll(filepath.Join(state, "adapters", "bin"), 0700)
	os.WriteFile(filepath.Join(state, "adapters", "bin", "dlv"), []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(filepath.Join(state, "adapters", "bin", "dlv.rhun-version"), []byte("v1.26.0\n"), 0600) // an old name
	t.Setenv("FLINT_ADAPTERS", shared)
	p := &pages{state: state}
	p.moveIn()
	dlv := filepath.Join(shared, "bin", "dlv")
	if !exists(dlv) || exists(filepath.Join(state, "adapters", "bin")) {
		t.Fatal("not moved")
	}
	if v := p.installedDelve(dlv); v != "v1.26.0" {
		t.Fatalf("version %q", v)
	}
	p.moveIn() // again: nothing to do
	if !exists(dlv) {
		t.Fatal("gone")
	}
}

func TestPythonRunStartsTheInterpreterItself(t *testing.T) {
	a := &runAdapter{lang: "python", l: runLaunch{Program: "/p/a.py", Python: "/p/.venv/bin/python"}}
	if err := a.build(); err != nil || a.bin != "/p/.venv/bin/python" || strings.Join(a.pre, " ") != "-u "+filepath.FromSlash("/p/a.py") {
		t.Fatal(err, a.bin, a.pre)
	}
	a = &runAdapter{lang: "python", l: runLaunch{Module: "pytest"}}
	if err := a.build(); err != nil || a.bin != "python3" || strings.Join(a.pre, " ") != "-u -m pytest" {
		t.Fatal(err, a.bin, a.pre)
	}
	if (&runAdapter{lang: "python"}).build() == nil {
		t.Fatal("no program and no module is an error")
	}
}

func TestNodeRunStartsNodeItself(t *testing.T) {
	a := &runAdapter{lang: "node", l: runLaunch{Program: "/p/src/index.ts", RuntimeExecutable: "/n/bin/node", RuntimeArgs: json.RawMessage(`["--require","tsx/cjs"]`)}}
	if err := a.build(); err != nil || a.bin != filepath.FromSlash("/n/bin/node") || strings.Join(a.pre, " ") != "--require tsx/cjs "+filepath.FromSlash("/p/src/index.ts") {
		t.Fatal(err, a.bin, a.pre)
	}
	a = &runAdapter{lang: "node", l: runLaunch{Program: "/p/a.js"}}
	if err := a.build(); err != nil || a.bin != "node" || strings.Join(a.pre, " ") != filepath.FromSlash("/p/a.js") {
		t.Fatal(err, a.bin, a.pre)
	}
	a = &runAdapter{lang: "node", l: runLaunch{RuntimeExecutable: "npm", RuntimeArgs: json.RawMessage(`"run dev"`)}}
	if err := a.build(); err != nil || a.bin != "npm" || strings.Join(a.pre, " ") != "run dev" {
		t.Fatal(err, a.bin, a.pre)
	}
	if (&runAdapter{lang: "node"}).build() == nil {
		t.Fatal("no program and no runtimeArgs is an error")
	}
}

func TestResolveNodeRunWithoutTheDebugger(t *testing.T) {
	d := &debug{project: "/p"}
	c := flintext.DebugConfig{}
	c.Set("program", flintext.DebugStr("/p/a.js"))
	out, err := d.resolveNode(flintext.DebugResolveRequest{Config: c, Request: "launch", NoDebug: true})
	if err != nil || out.String("type") != "run" || out.String("runner") != "node" || out.String("cwd") != "/p" {
		t.Fatal(err, out)
	}
	out, _ = d.resolveNode(flintext.DebugResolveRequest{Config: c, Request: "launch"})
	if out.String("type") != "pwa-node" {
		t.Fatal(out)
	}
}

func TestNativeRunStartsTheProgramItself(t *testing.T) {
	a := &runAdapter{lang: "exec", l: runLaunch{Program: "/p/hello"}}
	if err := a.build(); err != nil || a.bin != filepath.FromSlash("/p/hello") || len(a.pre) != 0 {
		t.Fatal(err, a.bin, a.pre)
	}
	if (&runAdapter{lang: "exec"}).build() == nil {
		t.Fatal("no program is an error")
	}
	d := &debug{project: "/p"}
	c := flintext.DebugConfig{}
	c.Set("program", flintext.DebugStr("/p/hello"))
	out, err := d.resolveC(flintext.DebugResolveRequest{Config: c, Request: "launch", NoDebug: true})
	if err != nil || out.String("type") != "run" || out.String("runner") != "exec" || out.String("cwd") != "/p" {
		t.Fatal(err, out)
	}
	if out, _ := d.resolveC(flintext.DebugResolveRequest{Config: c, Request: "launch"}); out != nil {
		t.Fatal("Debug stays lldb-dap's", out)
	}
}
