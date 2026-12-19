// Copyright (c) 2026, the go-macos authors. All rights reserved.
// Use of this source code is governed by a BSD-3-Clause license that can be
// found in the LICENSE file.

// Package launchagent keeps a program running across logouts and restarts.
//
// A program a person started in a terminal ends with the terminal, and a
// program that ends is a queue that stops, a watcher that stops watching, a
// sync that silently falls behind. Something has to tell macOS to start it
// again, and there are two ways to say so:
//
//   - [Install] writes a plist into ~/Library/LaunchAgents, which is path and
//     file work — no cgo, nothing macOS-only — and works for anything,
//     including a bare executable in /usr/local/bin and a macOS older than 13.
//     It is also invisible to the person who owns the machine: the item shows
//     up in System Settings as a reverse-DNS label with no name and no icon,
//     and nothing tells the program when they switch it off.
//
//   - [Enable] prefers SMAppService when the process is inside an application
//     bundle, through github.com/go-macos/servicemanagement. That is what Apple
//     supports since macOS 13, it appears under the application's own name, and
//     the person can turn it off — which [State] can then report, and which the
//     plist can never tell you.
//
// [Enable], [State] and [Disable] choose between the two and say which one they
// used. [Install], [Remove], [Installed], [Path] and [Dir] are the plist alone,
// unchanged: they still mean exactly what they meant, so a caller that wants
// the file and nothing else still gets it.
//
// Everything here is CGO_ENABLED=0 and builds and is tested on every platform;
// off darwin, servicemanagement reports itself unsupported and the plist is
// what is left, which is what lets a cross-compiling build write one.
package launchagent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Spec is the program to keep running.
type Spec struct {
	// Label identifies the agent to launchd, in reverse-DNS form. It is also
	// the plist's file name, and what Remove and Installed are given.
	Label string
	// Program is the executable, and Args what follows it. The program is
	// named absolutely: launchd starts it from no particular directory and
	// with no particular PATH.
	Program string
	Args    []string
	// WorkingDir is where the program runs. Empty leaves launchd's choice.
	WorkingDir string
	// RunAtLoad starts it when the user logs in, which is what makes this
	// survive a restart rather than merely a terminal closing.
	RunAtLoad bool
	// KeepAlive starts it again when it exits. A program that means to
	// finish should leave this false, or launchd will fight it.
	KeepAlive bool
	// StdoutPath and StderrPath are where its output goes. A service with
	// nowhere to write is a service nobody can diagnose.
	StdoutPath string
	StderrPath string
	// ThrottleInterval is the least number of seconds launchd leaves between
	// two starts of the program (launchd.plist(5): default 10). Zero leaves
	// the key out, so launchd's default applies; a negative value is refused.
	// Ignored (but validated) when [Enable] registers through SMAppService.
	ThrottleInterval int
	// Environment is added to the program's environment (the plist's
	// EnvironmentVariables, a dictionary of strings). Written in name order.
	// The plist is a readable file: put no secret here, name a file that
	// holds it instead. A name that is empty or holds "=" or NUL, and a name
	// or value XML cannot represent (or that starts with U+FEFF, which the
	// system's reader drops), are refused. Ignored (but validated) when
	// [Enable] registers through SMAppService.
	Environment map[string]string
}

// Seams: the failures below belong to a machine, not to a path, and none can
// be arranged on a working one.
var (
	homeDir   = os.UserHomeDir
	mkdirAll  = os.MkdirAll
	writeFile = writeAtomic
	remove    = os.Remove
	stat      = os.Stat
)

// Dir is where a user's own agents live.
func Dir() (string, error) {
	home, err := homeDir()
	if err != nil {
		return "", fmt.Errorf("launchagent: %w", err)
	}
	return filepath.Join(home, "Library", "LaunchAgents"), nil
}

// Path is where the agent with this label is kept, whether or not it is there.
func Path(label string) (string, error) {
	if err := checkLabel(label); err != nil {
		return "", err
	}
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, label+".plist"), nil
}

// checkLabel refuses what cannot be a file name.
//
// A label reaches the filesystem as a path, so one carrying a separator would
// write the agent somewhere nobody asked for — and launchd would never find it
// there, which is a service that silently never runs.
func checkLabel(label string) error {
	switch {
	case label == "":
		return errors.New("launchagent: an agent with no label")
	case strings.ContainsAny(label, `/\`), label == "." || label == "..":
		return fmt.Errorf("launchagent: %q cannot be a file name", label)
	}
	return nil
}

// Install writes the agent and reports where it put it.
//
// It does not ask launchd to load it: that is a running session's business,
// and a build or an installer has no session to speak for. RunAtLoad covers
// the next login, which is the case this exists for.
func Install(s Spec) (string, error) {
	if err := checkLabel(s.Label); err != nil {
		return "", err
	}
	if s.Program == "" {
		return "", errors.New("launchagent: an agent with nothing to run")
	}
	if err := s.validate(); err != nil {
		return "", err
	}
	path, err := Path(s.Label)
	if err != nil {
		return "", err
	}
	if err := mkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("launchagent: create %s: %w", filepath.Dir(path), err)
	}
	if err := writeFile(path, []byte(s.plist()), 0o644); err != nil {
		return "", fmt.Errorf("launchagent: write %s: %w", path, err)
	}
	return path, nil
}

// writeAtomic puts data at path through a temporary file in the same directory:
// written, given mode perm explicitly (whatever the umask), synced, then renamed
// over the target, so a full disk or a crash leaves the previous agent intact.
// The temporary file is removed on every failure. The rename replaces a symlink
// at path rather than following it, and the new file gets perm even if an older
// one had another mode.
func writeAtomic(path string, data []byte, perm os.FileMode) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(tmp)
		}
	}()
	steps := []func() error{
		func() error { return f.Chmod(perm) },
		func() error { _, err := f.Write(data); return err },
		f.Sync,
		f.Close,
		func() error { return os.Rename(tmp, path) },
	}
	for _, step := range steps {
		if err = step(); err != nil {
			return err
		}
	}
	return nil
}

// Remove takes the agent away. An agent that is not there is not an error:
// asking for it to be gone and finding it gone is the outcome wanted.
func Remove(label string) error {
	path, err := Path(label)
	if err != nil {
		return err
	}
	if err := remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("launchagent: remove %s: %w", path, err)
	}
	return nil
}

// Installed reports whether the agent is there.
func Installed(label string) (bool, error) {
	path, err := Path(label)
	if err != nil {
		return false, err
	}
	if _, err := stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("launchagent: %s: %w", path, err)
	}
	return true, nil
}

// plist is what launchd reads.
func (s Spec) plist() string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	str := func(k, v string) { fmt.Fprintf(&b, "\t<key>%s</key>\n\t<string>%s</string>\n", k, escape(v)) }
	boolean := func(k string, v bool) {
		if v {
			fmt.Fprintf(&b, "\t<key>%s</key>\n\t<true/>\n", k)
		}
	}
	str("Label", s.Label)
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, a := range append([]string{s.Program}, s.Args...) {
		fmt.Fprintf(&b, "\t\t<string>%s</string>\n", escape(a))
	}
	b.WriteString("\t</array>\n")
	if s.WorkingDir != "" {
		str("WorkingDirectory", s.WorkingDir)
	}
	if s.StdoutPath != "" {
		str("StandardOutPath", s.StdoutPath)
	}
	if s.StderrPath != "" {
		str("StandardErrorPath", s.StderrPath)
	}
	boolean("RunAtLoad", s.RunAtLoad)
	boolean("KeepAlive", s.KeepAlive)
	if s.ThrottleInterval > 0 {
		fmt.Fprintf(&b, "\t<key>ThrottleInterval</key>\n\t<integer>%d</integer>\n", s.ThrottleInterval)
	}
	if len(s.Environment) > 0 {
		names := make([]string, 0, len(s.Environment))
		for k := range s.Environment {
			names = append(names, k)
		}
		sort.Strings(names)
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
		for _, k := range names {
			fmt.Fprintf(&b, "\t\t<key>%s</key>\n\t\t<string>%s</string>\n", escape(k), escape(s.Environment[k]))
		}
		b.WriteString("\t</dict>\n")
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// validate refuses a Spec that would write a plist launchd ignores or
// rejects: every string that reaches the file must be text XML 1.0 can carry,
// and the new fields must be what launchd.plist(5) says they are (an integer
// of seconds, a dictionary of strings). It names the field at fault.
func (s Spec) validate() error {
	fields := []struct{ name, v string }{
		{"Label", s.Label}, {"Program", s.Program}, {"WorkingDir", s.WorkingDir},
		{"StdoutPath", s.StdoutPath}, {"StderrPath", s.StderrPath},
	}
	for i, a := range s.Args {
		fields = append(fields, struct{ name, v string }{fmt.Sprintf("Args[%d]", i), a})
	}
	for _, f := range fields {
		if !xmlText(f.v) {
			return fmt.Errorf("launchagent: %s cannot be written in XML", f.name)
		}
	}
	if s.ThrottleInterval < 0 {
		return fmt.Errorf("launchagent: ThrottleInterval %d is negative", s.ThrottleInterval)
	}
	for k, v := range s.Environment {
		switch {
		case k == "":
			return errors.New("launchagent: an environment variable with no name")
		case strings.ContainsAny(k, "=\x00"):
			return fmt.Errorf("launchagent: environment name %q holds = or NUL", k)
		case !xmlText(k):
			return fmt.Errorf("launchagent: environment name %q cannot be written in XML", k)
		case !xmlText(v):
			return fmt.Errorf("launchagent: the value of %s cannot be written in XML", k)
		}
	}
	return nil
}

// xmlText reports whether XML 1.0 can carry s: valid UTF-8 and only the
// characters its Char production allows (no NUL or other C0 controls but tab,
// LF, CR; no U+FFFE or U+FFFF).
func xmlText(s string) bool {
	// A leading U+FEFF is legal XML text but the system's reader drops it, so
	// the value would not read back as written.
	if !utf8.ValidString(s) || strings.HasPrefix(s, "\uFEFF") {
		return false
	}
	for _, r := range s {
		ok := r == '\t' || r == '\n' || r == '\r' || (r >= 0x20 && r <= 0xD7FF) ||
			(r >= 0xE000 && r <= 0xFFFD) || (r >= 0x10000 && r <= 0x10FFFF)
		if !ok {
			return false
		}
	}
	return true
}

// escape keeps a path with an ampersand in it from ending the document early.
// A plist is XML, and a file called "rock & roll" is a file somebody has. A
// carriage return is written as a character reference, which a parser would
// otherwise fold into a line feed.
func escape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#13;")
	return r.Replace(s)
}
