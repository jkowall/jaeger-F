// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package workflowinjection

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}

// TestPullRequestLabelNamesAreNotExecuted is the spec for the pull request
// label shell injection. It fails while a label name is still spliced into a
// workflow run script, and passes once every such step passes the names
// through the environment and treats them as data.
func TestPullRequestLabelNamesAreNotExecuted(t *testing.T) {
	root := moduleRoot(t)
	cases := []struct {
		name   string
		labels func(payload string) []string
	}{
		{
			name:   "substitution-without-changelog-prefix",
			labels: func(payload string) []string { return []string{"bug", payload} },
		},
		{
			name:   "backtick-without-changelog-prefix",
			labels: func(payload string) []string { return []string{payload} },
		},
		{
			name: "substitution-beside-changelog-label",
			labels: func(payload string) []string {
				return []string{"changelog:bug", payload}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			marker := shortMarker()
			t.Cleanup(func() { _ = os.Remove(marker) })
			payload := shellPayload(tc.name, marker)
			if len(payload) > 50 {
				t.Fatalf("label name %q is %d characters; GitHub documents a 50 character maximum", payload, len(payload))
			}
			if strings.Contains(strings.ToLower(payload), "changelog:") && !strings.Contains(tc.name, "beside-changelog") {
				t.Fatalf("payload %q contains the changelog prefix and would not reach the changelog step", payload)
			}
			labels := tc.labels(payload)
			event := pullRequestEvent(labels)
			ranChangelog := false
			ranOrchestrator := false
			for _, file := range workflowFiles(t, root) {
				steps := stepsReferencingLabels(t, file)
				for _, step := range steps {
					ran := executeStep(t, filepath.Base(file), step, event, marker, payload)
					switch filepath.Base(file) {
					case "pr-changelog-label.yml":
						ranChangelog = ran
					case "ci-orchestrator.yml":
						ranOrchestrator = ran
					}
				}
			}
			if !ranOrchestrator {
				t.Fatal("ci-orchestrator.yml did not execute its label step")
			}
			if !labelListHasChangelogPrefix(labels) && !ranChangelog {
				t.Fatal("pr-changelog-label.yml did not execute its label step")
			}
		})
	}
}

func shellPayload(testName, marker string) string {
	if strings.Contains(testName, "backtick") {
		return "`touch " + marker + "`"
	}
	return "$(touch " + marker + ")"
}

func shortMarker() string {
	return fmt.Sprintf("/tmp/j%06x", time.Now().UnixNano()&0xffffff)
}

func pullRequestEvent(labels []string) evalContext {
	return evalContext{
		eventName:   "pull_request",
		ref:         "refs/pull/1/merge",
		login:       "outsider",
		association: "CONTRIBUTOR",
		labels:      labels,
	}
}

func labelListHasChangelogPrefix(labels []string) bool {
	return strings.Contains(strings.ToLower(strings.Join(labels, ",")), "changelog:")
}

type workflowStep struct {
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

func workflowFiles(t *testing.T, root string) []string {
	t.Helper()
	dir := filepath.Join(root, ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read workflows: %v", err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files
}

func stepsReferencingLabels(t *testing.T, path string) []workflowStep {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var doc struct {
		Jobs map[string]struct {
			Steps []workflowStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var steps []workflowStep
	for _, job := range doc.Jobs {
		for _, step := range job.Steps {
			if referencesLabelNames(step) {
				steps = append(steps, step)
			}
		}
	}
	return steps
}

func referencesLabelNames(step workflowStep) bool {
	if strings.Contains(step.Run, "pull_request.labels") || strings.Contains(step.If, "pull_request.labels") {
		return true
	}
	for _, value := range step.Env {
		if strings.Contains(value, "pull_request.labels") {
			return true
		}
	}
	return false
}

func executeStep(t *testing.T, workflow string, step workflowStep, event evalContext, marker, payload string) bool {
	t.Helper()
	// Each step is judged on its own. A marker left by an earlier step is not
	// evidence about this one.
	_ = os.Remove(marker)
	if strings.TrimSpace(step.If) != "" {
		result, err := evalExpr(event, step.If)
		if err != nil {
			t.Fatalf("%s step %q if: %v", workflow, step.Name, err)
		}
		run, err := asBool(result)
		if err != nil {
			t.Fatalf("%s step %q if result: %v", workflow, step.Name, err)
		}
		if !run {
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("%s step %q was skipped after creating %s", workflow, step.Name, marker)
			}
			return false
		}
	}
	if strings.TrimSpace(step.Run) == "" {
		t.Fatalf("%s step %q references labels but has no run script", workflow, step.Name)
	}
	script, err := expandExpressions(event, step.Run)
	if err != nil {
		t.Fatalf("%s step %q run: %v", workflow, step.Name, err)
	}
	env := os.Environ()
	env = setEnv(env, "GITHUB_OUTPUT", filepath.Join(t.TempDir(), "github-output"))
	for key, value := range step.Env {
		expanded, err := expandExpressions(event, value)
		if err != nil {
			t.Fatalf("%s step %q env %s: %v", workflow, step.Name, key, err)
		}
		env = setEnv(env, key, expanded)
	}
	stubDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stubDir, "gh"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write gh stub: %v", err)
	}
	env = setEnv(env, "PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	scriptPath := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// actions/runner ScriptHandler invokes the bash binary with sh's
	// argument format "-e {0}" when the workflow does not set shell.
	cmd := exec.CommandContext(ctx, "bash", "-e", scriptPath)
	cmd.Env = env
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err = cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("%s step %q timed out", workflow, step.Name)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Errorf("%s step %q executed the label name as shell\nmarker %s was created\nexit: %v\nstdout:\n%s\nscript:\n%s",
			workflow, step.Name, marker, err, output.String(), script)
	}
	if !strings.Contains(output.String(), payload) {
		t.Errorf("%s step %q did not keep the label name as data in its output\nexit: %v\nstdout:\n%s",
			workflow, step.Name, err, output.String())
	}
	return true
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// Expression evaluation follows the Actions runner at
// actions/runner 4812b901a6bfdbca2366376b798a6c1d28c4371f:
// TemplateReader.ParseScalar splits a string on ${{ }}, Format appends each
// expression result without shell escaping, Join concatenates array elements,
// and Contains on a string is an ordinal-ignore-case substring test.

type kind int

const (
	kindNull kind = iota
	kindBool
	kindString
	kindSeq
	kindObj
)

type value struct {
	kind kind
	b    bool
	s    string
	seq  []value
	obj  map[string]value
}

type evalContext struct {
	eventName   string
	ref         string
	login       string
	association string
	labels      []string
}

func (c evalContext) github() value {
	labels := make([]value, 0, len(c.labels))
	for _, name := range c.labels {
		labels = append(labels, value{kind: kindObj, obj: map[string]value{
			"name": {kind: kindString, s: name},
		}})
	}
	return value{kind: kindObj, obj: map[string]value{
		"event_name": {kind: kindString, s: c.eventName},
		"ref":        {kind: kindString, s: c.ref},
		"token":      {kind: kindString, s: "placeholder-token"},
		"event": {kind: kindObj, obj: map[string]value{
			"pull_request": {kind: kindObj, obj: map[string]value{
				"labels":             {kind: kindSeq, seq: labels},
				"author_association": {kind: kindString, s: c.association},
				"user": {kind: kindObj, obj: map[string]value{
					"login": {kind: kindString, s: c.login},
				}},
			}},
		}},
	}}
}

func expandExpressions(event evalContext, raw string) (string, error) {
	var b strings.Builder
	i := 0
	for i < len(raw) {
		start := strings.Index(raw[i:], "${{")
		if start < 0 {
			b.WriteString(raw[i:])
			break
		}
		start += i
		b.WriteString(raw[i:start])
		inString := false
		end := -1
		for j := start + 3; j < len(raw); j++ {
			if raw[j] == '\'' {
				inString = !inString
				continue
			}
			if !inString && raw[j] == '}' && raw[j-1] == '}' {
				end = j
				break
			}
		}
		if end < 0 {
			return "", fmt.Errorf("unclosed expression in %q", raw[start:])
		}
		expr := strings.TrimSpace(raw[start+3 : end-1])
		result, err := evalExpr(event, expr)
		if err != nil {
			return "", err
		}
		text, err := convertToString(result)
		if err != nil {
			return "", err
		}
		b.WriteString(text)
		i = end + 1
	}
	return b.String(), nil
}

func evalExpr(event evalContext, expr string) (value, error) {
	p := &parser{s: expr, github: event.github()}
	v, err := p.parseOr()
	if err != nil {
		return value{}, err
	}
	p.skip()
	if p.i != len(p.s) {
		return value{}, fmt.Errorf("trailing %q in %q", p.s[p.i:], expr)
	}
	return v, nil
}

type parser struct {
	s      string
	i      int
	github value
}

func (p *parser) parseOr() (value, error) {
	left, err := p.parseAnd()
	if err != nil {
		return value{}, err
	}
	for p.match("||") {
		right, err := p.parseAnd()
		if err != nil {
			return value{}, err
		}
		lb, err := asBool(left)
		if err != nil {
			return value{}, err
		}
		rb, err := asBool(right)
		if err != nil {
			return value{}, err
		}
		left = value{kind: kindBool, b: lb || rb}
	}
	return left, nil
}

func (p *parser) parseAnd() (value, error) {
	left, err := p.parseCmp()
	if err != nil {
		return value{}, err
	}
	for p.match("&&") {
		right, err := p.parseCmp()
		if err != nil {
			return value{}, err
		}
		lb, err := asBool(left)
		if err != nil {
			return value{}, err
		}
		rb, err := asBool(right)
		if err != nil {
			return value{}, err
		}
		left = value{kind: kindBool, b: lb && rb}
	}
	return left, nil
}

func (p *parser) parseCmp() (value, error) {
	left, err := p.parsePrimary()
	if err != nil {
		return value{}, err
	}
	for {
		switch {
		case p.match("=="):
			right, err := p.parsePrimary()
			if err != nil {
				return value{}, err
			}
			left = value{kind: kindBool, b: abstractEqual(left, right)}
		case p.match("!="):
			right, err := p.parsePrimary()
			if err != nil {
				return value{}, err
			}
			left = value{kind: kindBool, b: !abstractEqual(left, right)}
		default:
			return left, nil
		}
	}
}

func (p *parser) parsePrimary() (value, error) {
	p.skip()
	if p.i >= len(p.s) {
		return value{}, fmt.Errorf("unexpected end of expression")
	}
	if p.s[p.i] == '\'' {
		text, err := p.parseString()
		if err != nil {
			return value{}, err
		}
		return value{kind: kindString, s: text}, nil
	}
	if !isIdentStart(p.s[p.i]) {
		return value{}, fmt.Errorf("unexpected %q", p.s[p.i:])
	}
	name := p.parseIdent()
	p.skip()
	if p.i < len(p.s) && p.s[p.i] == '(' {
		return p.call(name)
	}
	switch name {
	case "true":
		return value{kind: kindBool, b: true}, nil
	case "false":
		return value{kind: kindBool, b: false}, nil
	}
	return p.parsePath(name)
}

func (p *parser) call(name string) (value, error) {
	args, err := p.parseArgs()
	if err != nil {
		return value{}, err
	}
	switch strings.ToLower(name) {
	case "join":
		if len(args) < 1 || len(args) > 2 {
			return value{}, fmt.Errorf("join expects 1 or 2 arguments")
		}
		sep := ","
		if len(args) == 2 {
			sep, err = convertToString(args[1])
			if err != nil {
				return value{}, err
			}
		}
		return value{kind: kindString, s: joinValues(args[0], sep)}, nil
	case "contains":
		if len(args) != 2 {
			return value{}, fmt.Errorf("contains expects 2 arguments")
		}
		return value{kind: kindBool, b: containsValue(args[0], args[1])}, nil
	default:
		return value{}, fmt.Errorf("unsupported function %s", name)
	}
}

func (p *parser) parseArgs() ([]value, error) {
	if err := p.expect("("); err != nil {
		return nil, err
	}
	p.skip()
	if p.i < len(p.s) && p.s[p.i] == ')' {
		p.i++
		return nil, nil
	}
	var args []value
	for {
		arg, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		args = append(args, arg)
		p.skip()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		break
	}
	if err := p.expect(")"); err != nil {
		return nil, err
	}
	return args, nil
}

func (p *parser) parsePath(name string) (value, error) {
	current, err := p.lookup(name)
	if err != nil {
		return value{}, err
	}
	for {
		p.skip()
		if p.i >= len(p.s) || p.s[p.i] != '.' {
			return current, nil
		}
		p.i++
		p.skip()
		if p.i >= len(p.s) {
			return value{}, fmt.Errorf("trailing dot")
		}
		if p.s[p.i] == '*' {
			p.i++
			current = wildcard(current)
			continue
		}
		if !isIdentStart(p.s[p.i]) {
			return value{}, fmt.Errorf("expected property at %q", p.s[p.i:])
		}
		current = property(current, p.parseIdent())
	}
}

func (p *parser) lookup(name string) (value, error) {
	if name == "github" {
		return p.github, nil
	}
	return value{}, fmt.Errorf("unknown context %s", name)
}

func (p *parser) parseString() (string, error) {
	if err := p.expect("'"); err != nil {
		return "", err
	}
	var b strings.Builder
	for p.i < len(p.s) {
		if p.s[p.i] == '\'' {
			if p.i+1 < len(p.s) && p.s[p.i+1] == '\'' {
				b.WriteByte('\'')
				p.i += 2
				continue
			}
			p.i++
			return b.String(), nil
		}
		b.WriteByte(p.s[p.i])
		p.i++
	}
	return "", fmt.Errorf("unterminated string")
}

func (p *parser) parseIdent() string {
	start := p.i
	p.i++
	for p.i < len(p.s) && isIdentCont(p.s[p.i]) {
		p.i++
	}
	return p.s[start:p.i]
}

func (p *parser) match(tok string) bool {
	p.skip()
	if strings.HasPrefix(p.s[p.i:], tok) {
		p.i += len(tok)
		return true
	}
	return false
}

func (p *parser) expect(tok string) error {
	p.skip()
	if !strings.HasPrefix(p.s[p.i:], tok) {
		return fmt.Errorf("expected %q at %q", tok, p.rest())
	}
	p.i += len(tok)
	return nil
}

func (p *parser) skip() {
	for p.i < len(p.s) && unicode.IsSpace(rune(p.s[p.i])) {
		p.i++
	}
}

func (p *parser) rest() string {
	if p.i >= len(p.s) {
		return ""
	}
	return p.s[p.i:]
}

func isIdentStart(b byte) bool {
	return b == '_' || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isIdentCont(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

func property(current value, name string) value {
	switch current.kind {
	case kindObj:
		if child, ok := current.obj[name]; ok {
			return child
		}
		return value{}
	case kindSeq:
		var out []value
		for _, item := range current.seq {
			if item.kind == kindObj {
				if child, ok := item.obj[name]; ok {
					out = append(out, child)
				}
			}
		}
		return value{kind: kindSeq, seq: out}
	default:
		return value{}
	}
}

func wildcard(current value) value {
	switch current.kind {
	case kindSeq:
		return current
	case kindObj:
		var out []value
		for _, child := range current.obj {
			out = append(out, child)
		}
		return value{kind: kindSeq, seq: out}
	default:
		return value{kind: kindSeq}
	}
}

func joinValues(items value, sep string) string {
	if items.kind == kindSeq && len(items.seq) > 0 {
		var b strings.Builder
		first, _ := convertToString(items.seq[0])
		b.WriteString(first)
		for _, item := range items.seq[1:] {
			text, _ := convertToString(item)
			b.WriteString(sep)
			b.WriteString(text)
		}
		return b.String()
	}
	if items.kind == kindString || items.kind == kindBool || items.kind == kindNull {
		text, _ := convertToString(items)
		return text
	}
	return ""
}

func containsValue(left, right value) bool {
	if left.kind == kindString || left.kind == kindBool || left.kind == kindNull {
		hay, _ := convertToString(left)
		needle, _ := convertToString(right)
		return strings.Contains(strings.ToLower(hay), strings.ToLower(needle))
	}
	if left.kind == kindSeq {
		for _, item := range left.seq {
			if abstractEqual(item, right) {
				return true
			}
		}
	}
	return false
}

func abstractEqual(left, right value) bool {
	if left.kind == kindString && right.kind == kindString {
		return strings.EqualFold(left.s, right.s)
	}
	if left.kind == kindBool && right.kind == kindBool {
		return left.b == right.b
	}
	if left.kind == kindNull && right.kind == kindNull {
		return true
	}
	return false
}

func asBool(v value) (bool, error) {
	if v.kind != kindBool {
		return false, fmt.Errorf("expected a boolean, got %s", describe(v))
	}
	return v.b, nil
}

func convertToString(v value) (string, error) {
	switch v.kind {
	case kindNull:
		return "", nil
	case kindBool:
		if v.b {
			return "true", nil
		}
		return "false", nil
	case kindString:
		return v.s, nil
	default:
		return "", fmt.Errorf("cannot insert %s into a script", describe(v))
	}
}

func describe(v value) string {
	switch v.kind {
	case kindNull:
		return "null"
	case kindBool:
		return fmt.Sprintf("bool(%v)", v.b)
	case kindString:
		return fmt.Sprintf("string(%q)", v.s)
	case kindSeq:
		return "array"
	default:
		return "object"
	}
}
