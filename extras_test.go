// Copyright (c) 2026, the go-macos authors. All rights reserved.
// Use of this source code is governed by a BSD-3-Clause license that can be
// found in the LICENSE file.

package launchagent

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/go-macos/servicemanagement"
)

// parseDict reads the top-level <dict> of a plist with encoding/xml: keys map
// to a string, an integer (as text), a bool, an array of strings, or a nested
// string dictionary. It is the independent reader the round trip needs.
func parseDict(t *testing.T, raw string) map[string]any {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(raw))
	d.Strict = true
	next := func() xml.Token {
		for {
			tok, err := d.Token()
			if err != nil {
				t.Fatalf("parse: %v\n%s", err, raw)
			}
			if cd, ok := tok.(xml.CharData); ok && strings.TrimSpace(string(cd)) == "" {
				continue
			}
			return tok
		}
	}
	text := func() string {
		var sb strings.Builder
		for {
			tok, err := d.Token()
			if err != nil {
				t.Fatal(err)
			}
			switch v := tok.(type) {
			case xml.CharData:
				sb.Write(v)
			case xml.EndElement:
				return sb.String()
			}
		}
	}
	var value func(start xml.StartElement) any
	dict := func() map[string]any {
		m := map[string]any{}
		for {
			tok := next()
			if end, ok := tok.(xml.EndElement); ok && end.Name.Local == "dict" {
				return m
			}
			k := tok.(xml.StartElement)
			if k.Name.Local != "key" {
				t.Fatalf("expected <key>, got <%s>", k.Name.Local)
			}
			key := text()
			m[key] = value(next().(xml.StartElement))
		}
	}
	value = func(s xml.StartElement) any {
		switch s.Name.Local {
		case "string", "integer":
			return text()
		case "true":
			d.Skip()
			return true
		case "array":
			var out []string
			for {
				tok := next()
				if _, ok := tok.(xml.EndElement); ok {
					return out
				}
				out = append(out, text())
			}
		case "dict":
			return dict()
		}
		t.Fatalf("unexpected <%s>", s.Name.Local)
		return nil
	}
	for {
		tok := next()
		if s, ok := tok.(xml.StartElement); ok && s.Name.Local == "dict" {
			return dict()
		}
	}
}

// TestZeroExtrasLeaveThePlistUnchanged pins today's bytes: a caller that sets
// neither new field must get exactly the file earlier versions wrote.
func TestZeroExtrasLeaveThePlistUnchanged(t *testing.T) {
	got := Spec{Label: "io.example.a", Program: "/bin/a", Args: []string{"x"}, RunAtLoad: true, KeepAlive: true,
		StdoutPath: "/l"}.plist()
	want := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>io.example.a</string>
	<key>ProgramArguments</key>
	<array>
		<string>/bin/a</string>
		<string>x</string>
	</array>
	<key>StandardOutPath</key>
	<string>/l</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
</dict>
</plist>
`
	if got != want {
		t.Errorf("plist changed:\n%s", got)
	}
}

func TestThrottleAndEnvironmentRoundTrip(t *testing.T) {
	env := map[string]string{
		"ZED":  "last",
		"PATH": "/opt/homebrew/bin:/usr/bin",
		"AMP":  `a & b <c> "d" 'e'`,
		"NL":   "x\r\ny\tz",
		"UNI":  "héllo \U0001F600",
	}
	s := Spec{Label: "io.example.b", Program: "/bin/b", ThrottleInterval: 30, Environment: env}
	out := s.plist()
	if a, b := out, s.plist(); a != b {
		t.Fatal("output is not stable")
	}
	if strings.Index(out, "AMP") > strings.Index(out, "PATH") || strings.Index(out, "PATH") > strings.Index(out, "ZED") {
		t.Errorf("environment not in name order:\n%s", out)
	}
	m := parseDict(t, out)
	if m["ThrottleInterval"] != "30" {
		t.Errorf("ThrottleInterval = %v", m["ThrottleInterval"])
	}
	got, _ := m["EnvironmentVariables"].(map[string]any)
	want := map[string]any{}
	for k, v := range env {
		// A raw CR would be folded by a parser; escape keeps it as &#13;.
		want[k] = v
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("environment round trip:\n got %q\nwant %q", got, want)
	}
}

func TestExtrasAreValidated(t *testing.T) {
	base := Spec{Label: "io.example.c", Program: "/bin/c"}
	bad := map[string]Spec{}
	add := func(name string, f func(*Spec)) { s := base; f(&s); bad[name] = s }
	add("negative interval", func(s *Spec) { s.ThrottleInterval = -1 })
	add("empty name", func(s *Spec) { s.Environment = map[string]string{"": "v"} })
	add("equals in name", func(s *Spec) { s.Environment = map[string]string{"A=B": "v"} })
	add("NUL in name", func(s *Spec) { s.Environment = map[string]string{"A\x00": "v"} })
	add("NUL in value", func(s *Spec) { s.Environment = map[string]string{"A": "v\x00"} })
	add("control in value", func(s *Spec) { s.Environment = map[string]string{"A": "v\x01"} })
	add("U+FFFE in value", func(s *Spec) { s.Environment = map[string]string{"A": "v\ufffe"} })
	add("bad UTF-8 value", func(s *Spec) { s.Environment = map[string]string{"A": "v\xff"} })
	add("leading BOM in value", func(s *Spec) { s.Environment = map[string]string{"A": "\ufeffv"} })
	add("leading BOM in name", func(s *Spec) { s.Environment = map[string]string{"\ufeffA": "v"} })
	add("bad UTF-8 in Program", func(s *Spec) { s.Program = "/bin/\xff" })
	add("bad UTF-8 in Args", func(s *Spec) { s.Args = []string{"ok", "a\xffb"} })
	add("NUL in WorkingDir", func(s *Spec) { s.WorkingDir = "/a\x00" })
	add("control in StdoutPath", func(s *Spec) { s.StdoutPath = "/a\x01" })
	add("control in StderrPath", func(s *Spec) { s.StderrPath = "/a\x02" })
	add("control in Label", func(s *Spec) { s.Label = "io.example\x03" })
	add("control in name", func(s *Spec) { s.Environment = map[string]string{"A\x1b": "v"} })
	for name, s := range bad {
		home := ownHome(t)
		if _, err := Install(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if entries, _ := os.ReadDir(home); len(entries) != 0 {
			t.Errorf("%s: refused but wrote %v", name, entries)
		}
	}
	ownHome(t)
	if _, err := Install(Spec{Label: "io.example.c", Program: "/bin/c", ThrottleInterval: 0, Environment: map[string]string{"A": ""}}); err != nil {
		t.Errorf("empty value and zero interval refused: %v", err)
	}
}

// TestPlutilAcceptsTheOutput lints the written file with the system's own
// reader. It never loads an agent.
func TestPlutilAcceptsTheOutput(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("plutil is macOS only")
	}
	path, err := exec.LookPath("plutil")
	if err != nil {
		t.Skip("no plutil")
	}
	ownHome(t)
	p, err := Install(Spec{Label: "io.example.d", Program: "/bin/d", Args: []string{"a&b"}, RunAtLoad: true, KeepAlive: true,
		ThrottleInterval: 30, Environment: map[string]string{"PATH": "/usr/bin", "X": "a & <b>\r\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(path, "-lint", p).CombinedOutput(); err != nil {
		t.Fatalf("plutil -lint: %v\n%s", err, out)
	}
	// plutil's own JSON view is the check that launchd would read the
	// environment as strings, with the interval an integer.
	out, err := exec.Command(path, "-convert", "json", "-o", "-", p).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"ThrottleInterval":30`, `"PATH":"\/usr\/bin"`, `"X":"a & <b>\r\n"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("plutil sees %s, missing %s", out, want)
		}
	}
}

// TestRefusalNamesTheField: the caller must learn which string was at fault.
func TestRefusalNamesTheField(t *testing.T) {
	ownHome(t)
	for field, s := range map[string]Spec{
		"Program":    {Label: "l", Program: "/b\x00"},
		"Args[1]":    {Label: "l", Program: "/b", Args: []string{"a", "b\xff"}},
		"WorkingDir": {Label: "l", Program: "/b", WorkingDir: "\x01"},
		"StdoutPath": {Label: "l", Program: "/b", StdoutPath: "\x01"},
		"StderrPath": {Label: "l", Program: "/b", StderrPath: "\x01"},
		"Label":      {Label: "l\x01", Program: "/b"},
	} {
		if _, err := Install(s); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: err = %v", field, err)
		}
	}
}

// TestCRIsEscapedInEveryField: a raw CR would be folded to LF by a parser.
func TestCRIsEscapedInEveryField(t *testing.T) {
	out := Spec{Label: "l", Program: "/a\rb", Args: []string{"c\rd"}, WorkingDir: "w\r", StdoutPath: "o\r", StderrPath: "e\r"}.plist()
	if strings.Contains(out, "\r") {
		t.Errorf("raw CR in the plist:\n%q", out)
	}
	m := parseDict(t, out)
	if m["WorkingDirectory"] != "w\r" || m["StandardOutPath"] != "o\r" || m["StandardErrorPath"] != "e\r" {
		t.Errorf("round trip: %v", m)
	}
	if args := m["ProgramArguments"].([]string); args[0] != "/a\rb" || args[1] != "c\rd" {
		t.Errorf("args: %q", args)
	}
}

// TestEnableValidatesInABundle: the same Spec is refused on both paths.
func TestEnableValidatesInABundle(t *testing.T) {
	m := inBundle(servicemanagement.Enabled).install(t)
	ownHome(t)
	for _, s := range []Spec{
		{Label: "io.example.godl", ThrottleInterval: -1},
		{Label: "io.example.godl", Environment: map[string]string{"": "v"}},
	} {
		if reg, err := Enable(s); err == nil || reg.Enabled {
			t.Errorf("Enable(%+v) = %+v, %v", s, reg, err)
		}
	}
	if len(m.calls) != 0 {
		t.Errorf("SMAppService was called: %v", m.calls)
	}
}

func TestWriteIsAtomic(t *testing.T) {
	home := ownHome(t)
	s := Spec{Label: "io.example.at", Program: "/bin/a"}
	p, err := Install(s)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(p)

	// An older file with a loose mode, reached through a symlink: the new
	// file replaces the link and has mode 0644; the old target is untouched.
	target := filepath.Join(home, "elsewhere.plist")
	if err := os.WriteFile(target, []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(s); err != nil {
		t.Fatal(err)
	}
	// Windows keeps no Unix permission bits (the mode reads 0666), so the mode
	// is asserted where it exists.
	want := os.FileMode(0o644)
	if runtime.GOOS == "windows" {
		want = 0o666
	}
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != want {
		t.Errorf("after install: %v, %v", fi, err)
	}
	if b, _ := os.ReadFile(target); string(b) != "old" {
		t.Errorf("the symlink target was overwritten: %q", b)
	}

	// A failure leaves no temporary file and the previous agent intact: the
	// target is a directory, so the rename fails.
	bad := filepath.Join(dir, "io.example.dir.plist")
	if err := os.Mkdir(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "keep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(bad, []byte("x"), 0o644); err == nil {
		t.Fatal("renamed over a directory")
	}
	// ...and a directory that cannot hold a temporary file at all.
	if err := writeAtomic(filepath.Join(dir, "no", "such", "x.plist"), nil, 0o644); err == nil {
		t.Fatal("wrote into a missing directory")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
}
