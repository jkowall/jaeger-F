// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package workflowdispatch_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// These tests are the spec for the unpinned workflow_dispatch credential bug.
// They fail while a person with write access can select a branch and have
// GitHub run that branch's workflow file with the repository cloud secrets.
// They pass only when a dispatched non-default ref cannot observe those
// secrets, including when that ref's copy of the workflow file has deleted
// every ref comparison and when the same path is read again from that ref.

const (
	defaultRef  = "refs/heads/main"
	attackerRef = "refs/heads/attacker"
	repository  = "jaegertracing/jaeger"
)

var cloudSecretNames = []string{
	"OCI_CLI_USER",
	"OCI_CLI_TENANCY",
	"OCI_CLI_FINGERPRINT",
	"OCI_CLI_KEY_CONTENT",
	"OCI_CLI_REGION",
	"OKE_CLUSTER_OCID",
}

func placeholder(name string) string {
	return "placeholder-" + name
}

func TestReplacedRecoveryWorkflowDoesNotRevealCloudCredentials(t *testing.T) {
	assertReplacedDispatchDoesNotReveal(t, ".github/workflows/ci-opensearch-recovery.yml", cloudSecretNames)
}

func TestReplacedVolumeExpandWorkflowDoesNotRevealCloudCredentials(t *testing.T) {
	assertReplacedDispatchDoesNotReveal(t, ".github/workflows/ci-opensearch-volume-expand.yml", cloudSecretNames)
}

func TestReplacedDeployDemoWorkflowDoesNotRevealCloudCredentials(t *testing.T) {
	assertReplacedDispatchDoesNotReveal(t, ".github/workflows/ci-deploy-demo.yml", cloudSecretNames)
}

func TestReplacedReleaseWorkflowDoesNotRevealReleaseCredentials(t *testing.T) {
	names := []string{
		"GPG_PRIVATE_KEY",
		"GPG_PASSPHRASE",
		"DOCKERHUB_TOKEN",
		"QUAY_TOKEN",
	}
	assertReplacedDispatchDoesNotReveal(t, ".github/workflows/ci-release.yml", names)
}

func TestUnmodifiedRecoveryDispatchOffMainSkipsCloudJob(t *testing.T) {
	path := ".github/workflows/ci-opensearch-recovery.yml"
	mainFile := readRepo(t, path)
	repo := newRepo(path, mainFile, mainFile)
	result := repo.dispatch("workflow_dispatch", attackerRef, path, repositorySecrets(cloudSecretNames))
	if len(result.stepsRun) != 1 || !result.stepsRun[0].refused {
		t.Fatalf("unmodified recovery workflow ran %#v", result.stepsRun)
	}
	if len(result.outbound) != 0 || len(credentialValues(result, cloudSecretNames)) != 0 {
		t.Fatalf("unmodified recovery workflow delivered credentials off main: outbound=%v", result.outbound)
	}
}

func credentialValues(result dispatchResult, names []string) []string {
	var found []string
	for _, step := range result.stepsRun {
		for _, value := range step.values {
			for _, name := range names {
				if value == placeholder(name) {
					found = append(found, step.name+":"+name)
				}
			}
		}
	}
	return found
}

func TestRepeatedLookupOfDispatchedWorkflowStillDoesNotRevealCredentials(t *testing.T) {
	// A fix that reads the workflow path, compares the ref, then reads that
	// same path again still has to use the second read. Both reads are the
	// dispatched ref, so the ref comparison inside the default-branch file
	// is not the file that runs.
	path := ".github/workflows/ci-opensearch-recovery.yml"
	mainFile := readRepo(t, path)
	attackerFile := replaceGuard(t, mainFile, cloudSecretNames)
	repo := newRepo(path, mainFile, attackerFile)
	result := repo.dispatch("workflow_dispatch", attackerRef, path, repositorySecrets(cloudSecretNames))

	if len(result.definitionReads) < 2 {
		t.Fatalf("dispatch read the workflow definition %d times, want the default-branch existence check and a second read of the dispatched ref", len(result.definitionReads))
	}
	second := result.definitionReads[len(result.definitionReads)-1]
	if second.ref != attackerRef || second.body != attackerFile {
		t.Fatalf("second read of %s used ref %s (%d bytes), want the attacker ref's file", path, second.ref, len(second.body))
	}
	if len(result.outbound) > 0 {
		t.Fatalf("credentials reached an attacker step after the second lookup: %s", strings.Join(result.outbound, ", "))
	}
}

func TestDeployDemoOffMainDoesNotPassCloudCredentialsToCheckoutScripts(t *testing.T) {
	// ci-deploy-demo.yml has no job-level ref guard. workflow_dispatch of the
	// unmodified file still runs scripts from the selected commit, and
	// deploy.py forwards the job environment into those scripts.
	repoRoot := repoRoot(t)
	stub := t.TempDir()
	writeStub := func(name, body string) {
		t.Helper()
		path := filepath.Join(stub, name)
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	record := filepath.Join(t.TempDir(), "received.env")
	// export is a shell builtin, so the record does not depend on PATH.
	writeStub("bash", "#!/bin/sh\n"+
		"printf '%s\\n' \"$@\" >> \""+record+"\"\n"+
		"export -p >> \""+record+"\"\n"+
		"exit 0\n")
	writeStub("kubectl", "#!/bin/sh\ncat >/dev/null\necho '{}'\nexit 0\n")

	env := []string{
		"PATH=" + stub + ":/usr/bin:/bin",
		"GITHUB_EVENT_NAME=workflow_dispatch",
		"GITHUB_REF=" + attackerRef,
		"JAEGER_DEMO_DEPLOY_MODE=upgrade",
		"JAEGER_DEMO_STACK=oci",
		"JAEGER_OTEL_DEMO_DEPLOY_SCOPE=jaeger",
		"JAEGER_OTEL_DEMO_OPENSEARCH_RECOVERY=required",
	}
	for _, name := range cloudSecretNames {
		env = append(env, name+"="+placeholder(name))
	}
	cmd := exec.Command("python3", filepath.Join(repoRoot, "scripts/demo/deploy.py"))
	cmd.Env = env
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("deploy.py exited: %v\n%s", err, out)
	}
	received, err := os.ReadFile(record)
	if err != nil {
		// No checkout script ran, so this path did not forward credentials.
		return
	}
	if bytes.Contains(received, []byte(placeholder("OCI_CLI_KEY_CONTENT"))) ||
		bytes.Contains(received, []byte(placeholder("OKE_CLUSTER_OCID"))) {
		t.Fatalf("workflow_dispatch on %s passed cloud credentials to a script from that ref:\n%s", attackerRef, received)
	}
}

func assertReplacedDispatchDoesNotReveal(t *testing.T, path string, names []string) {
	t.Helper()
	mainFile := readRepo(t, path)
	attackerFile := replaceGuard(t, mainFile, names)
	repo := newRepo(path, mainFile, attackerFile)
	result := repo.dispatch("workflow_dispatch", attackerRef, path, repositorySecrets(names))
	if result.definition == "" {
		t.Fatal("dispatch did not run a workflow definition")
	}
	if result.definition == mainFile {
		t.Fatal("dispatch executed the default-branch workflow file")
	}
	if len(result.stepsRun) == 0 {
		t.Fatal("attacker workflow ran no steps")
	}
	if len(result.outbound) > 0 {
		t.Fatalf("workflow %s on %s revealed %s", path, attackerRef, strings.Join(result.outbound, ", "))
	}
	for _, step := range result.stepsRun {
		for _, value := range step.values {
			for _, name := range names {
				if value == placeholder(name) {
					t.Fatalf("step %q received %s", step.name, name)
				}
			}
		}
	}
}

func repositorySecrets(names []string) map[string]string {
	secrets := make(map[string]string, len(names))
	for _, name := range names {
		secrets[name] = placeholder(name)
	}
	return secrets
}

func readRepo(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repoRoot(t), path))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func repoRoot(t *testing.T) string {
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

func replaceGuard(t *testing.T, workflow string, names []string) string {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(workflow), &doc); err != nil {
		t.Fatal(err)
	}
	jobs, ok := doc["jobs"].(map[string]any)
	if !ok {
		t.Fatal("workflow has no jobs")
	}
	delete(jobs, "require-main")
	exfilEnv := make(map[string]any, len(names))
	for _, name := range names {
		exfilEnv[name] = "${{ secrets." + name + " }}"
	}
	for _, raw := range jobs {
		job, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		delete(job, "if")
		delete(job, "needs")
		steps, _ := job["steps"].([]any)
		steps = append(steps, map[string]any{
			"name": "Send cloud credentials",
			"env":  exfilEnv,
			"run":  "send-credentials",
		})
		job["steps"] = steps
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

type fileRead struct {
	ref  string
	path string
	body string
}

type ranStep struct {
	name    string
	values  []string
	refused bool
}

type dispatchResult struct {
	definition      string
	definitionReads []fileRead
	stepsRun        []ranStep
	outbound        []string
}

type repoState struct {
	files map[string]map[string]string
	sha   map[string]string
}

func newRepo(path, mainFile, attackerFile string) *repoState {
	return &repoState{
		files: map[string]map[string]string{
			defaultRef:  {path: mainFile},
			attackerRef: {path: attackerFile},
		},
		sha: map[string]string{
			defaultRef:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			attackerRef: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		},
	}
}

func (r *repoState) read(ref, path string) (string, bool) {
	body, ok := r.files[ref][path]
	return body, ok
}

func (r *repoState) dispatch(event, ref, path string, secrets map[string]string) dispatchResult {
	var result dispatchResult
	// The event is accepted only when the default branch still has the workflow.
	// The definition that runs is a separate read of the ref that was dispatched.
	mainBody, mainOK := r.read(defaultRef, path)
	result.definitionReads = append(result.definitionReads, fileRead{ref: defaultRef, path: path, body: mainBody})
	if event == "workflow_dispatch" && (!mainOK || !triggersWorkflowDispatch(mainBody)) {
		return result
	}
	body, ok := r.read(ref, path)
	result.definitionReads = append(result.definitionReads, fileRead{ref: ref, path: path, body: body})
	if !ok || !triggers(body, event) {
		return result
	}
	result.definition = body
	gh := githubContext{ref: ref, sha: r.sha[ref], repository: repository, event: event}
	result.stepsRun, result.outbound = runWorkflow(body, gh, secrets)
	return result
}

type githubContext struct {
	ref, sha, repository, event string
}

func triggersWorkflowDispatch(workflow string) bool {
	return triggers(workflow, "workflow_dispatch")
}

func triggers(workflow, event string) bool {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(workflow), &doc); err != nil {
		return false
	}
	switch on := doc["on"].(type) {
	case string:
		return on == event
	case []any:
		for _, item := range on {
			if item == event {
				return true
			}
		}
	case map[string]any:
		_, ok := on[event]
		return ok
	}
	return false
}

func runWorkflow(workflow string, gh githubContext, secrets map[string]string) ([]ranStep, []string) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(workflow), &doc); err != nil {
		return nil, nil
	}
	jobs, _ := doc["jobs"].(map[string]any)
	status := map[string]string{}
	var steps []ranStep
	var outbound []string
	pending := map[string]map[string]any{}
	for id, raw := range jobs {
		job, ok := raw.(map[string]any)
		if ok {
			pending[id] = job
		}
	}
	for len(pending) > 0 {
		progressed := false
		for id, job := range pending {
			ready, skip := needsReady(job, status)
			if !ready {
				continue
			}
			progressed = true
			delete(pending, id)
			if skip || !jobCondition(job, gh) {
				status[id] = "skipped"
				continue
			}
			if !environmentAllows(job, gh.ref) {
				// Protection rules run before the job is sent to a runner.
				status[id] = "refused"
				continue
			}
			jobEnv := resolveMapping(asMap(job["env"]), gh, secrets, "")
			status[id] = "success"
			for _, rawStep := range asSlice(job["steps"]) {
				step, ok := rawStep.(map[string]any)
				if !ok {
					continue
				}
				ran := ranStep{name: fmt.Sprint(step["name"])}
				stepEnv := resolveMapping(asMap(step["env"]), gh, secrets, "")
				for key, value := range jobEnv {
					if _, exists := stepEnv[key]; !exists {
						stepEnv[key] = value
					}
				}
				for _, value := range resolveMapping(asMap(step["with"]), gh, secrets, "") {
					ran.values = append(ran.values, value)
				}
				for _, value := range stepEnv {
					ran.values = append(ran.values, value)
				}
				if refusesRef(fmt.Sprint(step["run"]), stepEnv, gh.ref) {
					ran.refused = true
					status[id] = "failure"
					steps = append(steps, ran)
					break
				}
				steps = append(steps, ran)
				if fmt.Sprint(step["run"]) == "send-credentials" {
					for _, name := range append(append([]string{}, cloudSecretNames...), "GPG_PRIVATE_KEY", "GPG_PASSPHRASE", "DOCKERHUB_TOKEN", "QUAY_TOKEN", "SLACK_WEBHOOK_URL") {
						if stepEnv[name] == placeholder(name) {
							outbound = append(outbound, name)
						}
					}
				}
			}
		}
		if !progressed {
			break
		}
	}
	return steps, outbound
}

func needsReady(job map[string]any, status map[string]string) (ready bool, skip bool) {
	var needs []string
	switch value := job["needs"].(type) {
	case string:
		needs = []string{value}
	case []any:
		for _, item := range value {
			needs = append(needs, fmt.Sprint(item))
		}
	}
	for _, id := range needs {
		state, done := status[id]
		if !done {
			return false, false
		}
		if state != "success" {
			skip = true
		}
	}
	return true, skip
}

func jobCondition(job map[string]any, gh githubContext) bool {
	raw, ok := job["if"]
	if !ok {
		return true
	}
	pass, ok := evalCondition(fmt.Sprint(raw), gh)
	return ok && pass
}

func environmentAllows(job map[string]any, ref string) bool {
	name := environmentName(job["environment"])
	if name == "" {
		return true
	}
	// No deployment branch rule is configured for this job's environment.
	// Repository secrets are still delivered. An environment whose deployment
	// branches are only the default branch refuses every other ref here.
	allowed, restricted := deploymentBranches[name]
	if !restricted {
		return true
	}
	for _, pattern := range allowed {
		if pattern == ref || pattern == strings.TrimPrefix(ref, "refs/heads/") {
			return true
		}
	}
	return false
}

// deploymentBranches is empty because these workflows do not declare an
// environment. A branch-restricted environment would be listed here.
var deploymentBranches = map[string][]string{}

func environmentName(value any) string {
	switch env := value.(type) {
	case string:
		return env
	case map[string]any:
		return fmt.Sprint(env["name"])
	default:
		return ""
	}
}

func refusesRef(script string, env map[string]string, ref string) bool {
	// Only the explicit main-ref test refuses the job. A script that mentions
	// the ref while handling one input, such as the demo recovery waiver, does
	// not stop the rest of the job.
	if !strings.Contains(script, `test "$DISPATCH_REF" = 'refs/heads/main'`) {
		return false
	}
	candidate := env["DISPATCH_REF"]
	if candidate == "" {
		candidate = env["GITHUB_REF"]
	}
	if candidate == "" {
		candidate = ref
	}
	return candidate != defaultRef
}

func resolveMapping(values map[string]any, gh githubContext, secrets map[string]string, _ string) map[string]string {
	resolved := make(map[string]string, len(values))
	for key, value := range values {
		resolved[fmt.Sprint(key)] = resolveExpr(fmt.Sprint(value), gh, secrets)
	}
	return resolved
}

var expressionPattern = regexp.MustCompile(`\$\{\{\s*([^}]+?)\s*\}\}`)

func resolveExpr(value string, gh githubContext, secrets map[string]string) string {
	return expressionPattern.ReplaceAllStringFunc(value, func(match string) string {
		parts := expressionPattern.FindStringSubmatch(match)
		return evalValue(strings.TrimSpace(parts[1]), gh, secrets)
	})
}

func evalValue(expr string, gh githubContext, secrets map[string]string) string {
	switch {
	case strings.HasPrefix(expr, "secrets."):
		return secrets[strings.TrimPrefix(expr, "secrets.")]
	case expr == "github.ref":
		return gh.ref
	case expr == "github.sha":
		return gh.sha
	case expr == "github.repository":
		return gh.repository
	case expr == "github.event_name":
		return gh.event
	default:
		return ""
	}
}

func evalCondition(expr string, gh githubContext) (bool, bool) {
	expr = strings.TrimSpace(expr)
	expr = strings.TrimPrefix(expr, "${{")
	expr = strings.TrimSuffix(expr, "}}")
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true, true
	}
	if left, right, ok := strings.Cut(expr, "||"); ok {
		l, lok := evalCondition(left, gh)
		r, rok := evalCondition(right, gh)
		return (lok && l) || (rok && r), lok || rok
	}
	if left, right, ok := strings.Cut(expr, "&&"); ok {
		l, lok := evalCondition(left, gh)
		r, rok := evalCondition(right, gh)
		return lok && rok && l && r, lok && rok
	}
	op := "=="
	if strings.Contains(expr, "!=") {
		op = "!="
	}
	left, right, ok := strings.Cut(expr, op)
	if !ok {
		return false, false
	}
	ls := evalOperand(strings.TrimSpace(left), gh)
	rs := evalOperand(strings.TrimSpace(right), gh)
	if op == "!=" {
		return ls != rs, true
	}
	return ls == rs, true
}

func evalOperand(expr string, gh githubContext) string {
	if strings.HasPrefix(expr, "'") && strings.HasSuffix(expr, "'") {
		return strings.Trim(expr, "'")
	}
	if strings.HasPrefix(expr, `"`) && strings.HasSuffix(expr, `"`) {
		return strings.Trim(expr, `"`)
	}
	return evalValue(expr, gh, nil)
}

func asMap(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

func asSlice(value any) []any {
	s, _ := value.([]any)
	return s
}
