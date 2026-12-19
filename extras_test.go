// Copyright (c) 2026, the go-macos authors. All rights reserved.
// Use of this source code is governed by a BSD-3-Clause license that can be
// found in the LICENSE file.

package launchagent

import (
	"encoding/xml"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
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
		// An XML parser folds a raw CR; escapeText keeps it as &#13;, and
		// encoding/xml still folds CRLF only when raw, so it must survive.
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
