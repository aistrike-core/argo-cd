package webhook

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-playground/webhooks/v6/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj/argo-cd/v3/applicationset/generators"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// callCountingGenerator counts GenerateParams calls. The webhook must never call a network-backed generator.
type callCountingGenerator struct {
	calls atomic.Int64
}

func (g *callCountingGenerator) GetTemplate(_ *v1alpha1.ApplicationSetGenerator) *v1alpha1.ApplicationSetTemplate {
	return &v1alpha1.ApplicationSetTemplate{}
}

func (g *callCountingGenerator) GenerateParams(_ *v1alpha1.ApplicationSetGenerator, _ *v1alpha1.ApplicationSet, _ client.Client) ([]map[string]any, error) {
	g.calls.Add(1)
	return []map[string]any{{"organization": "aistrike-dev", "repository": "app-a", "url": "https://github.com/aistrike-dev/app-a.git"}}, nil
}

func (g *callCountingGenerator) GetRequeueAfter(_ *v1alpha1.ApplicationSetGenerator) time.Duration {
	return 0
}

func callCountingGenerators() (map[string]generators.Generator, map[string]*callCountingGenerator) {
	counters := map[string]*callCountingGenerator{
		"SCMProvider": {},
		"PullRequest": {},
		"Git":         {},
		"Plugin":      {},
		"Oci":         {},
	}
	terminal := map[string]generators.Generator{"List": generators.NewListGenerator()}
	for name, counter := range counters {
		terminal[name] = counter
	}
	nested := map[string]generators.Generator{
		"Matrix": generators.NewMatrixGenerator(terminal),
		"Merge":  generators.NewMergeGenerator(terminal),
	}
	all := map[string]generators.Generator{
		"Matrix": generators.NewMatrixGenerator(nested),
		"Merge":  generators.NewMergeGenerator(nested),
	}
	for name, g := range terminal {
		nested[name] = g
		all[name] = g
	}
	return all, counters
}

func scmGenerator(org string) *v1alpha1.SCMProviderGenerator {
	label := "^applications$"
	return &v1alpha1.SCMProviderGenerator{
		Github:  &v1alpha1.SCMProviderGeneratorGithub{Organization: org, AppSecretName: "creds"},
		Filters: []v1alpha1.SCMProviderGeneratorFilter{{LabelMatch: &label, PathsExist: []string{"k8s/environments/dev"}}},
	}
}

// templatedMergeAppSet is the shape of a temp-deploy ApplicationSet: MERGE( SCM x list, SCM x labelled pull
// requests ), the pull request generator templated with the SCM provider's parameters.
func templatedMergeAppSet(t *testing.T, org string) *v1alpha1.ApplicationSet {
	t.Helper()
	nestedMatrix := func(g ...v1alpha1.ApplicationSetNestedGenerator) *apiextensionsv1.JSON {
		raw, err := json.Marshal(v1alpha1.NestedMatrixGenerator{Generators: toTerminal(g)})
		require.NoError(t, err)
		return &apiextensionsv1.JSON{Raw: raw}
	}
	return &v1alpha1.ApplicationSet{Spec: v1alpha1.ApplicationSetSpec{
		GoTemplate: true,
		Generators: []v1alpha1.ApplicationSetGenerator{{Merge: &v1alpha1.MergeGenerator{
			MergeKeys: []string{"repository"},
			Generators: []v1alpha1.ApplicationSetNestedGenerator{
				{Matrix: nestedMatrix(
					v1alpha1.ApplicationSetNestedGenerator{SCMProvider: scmGenerator(org)},
					v1alpha1.ApplicationSetNestedGenerator{List: &v1alpha1.ListGenerator{Elements: []apiextensionsv1.JSON{{Raw: []byte(`{"type":"dev"}`)}}}},
				)},
				{Matrix: nestedMatrix(
					v1alpha1.ApplicationSetNestedGenerator{SCMProvider: scmGenerator(org)},
					v1alpha1.ApplicationSetNestedGenerator{PullRequest: &v1alpha1.PullRequestGenerator{Github: &v1alpha1.PullRequestGeneratorGithub{
						Owner:         "{{ .organization }}",
						Repo:          "{{ .repository }}",
						AppSecretName: "creds",
						Labels:        []string{"temp-deploy"},
					}}},
				)},
			},
		}}},
	}}
}

func toTerminal(g []v1alpha1.ApplicationSetNestedGenerator) v1alpha1.ApplicationSetTerminalGenerators {
	out := make(v1alpha1.ApplicationSetTerminalGenerators, 0, len(g))
	for _, n := range g {
		out = append(out, v1alpha1.ApplicationSetTerminalGenerator{
			List: n.List, Clusters: n.Clusters, Git: n.Git, SCMProvider: n.SCMProvider,
			ClusterDecisionResource: n.ClusterDecisionResource, PullRequest: n.PullRequest, Plugin: n.Plugin, Oci: n.Oci,
		})
	}
	return out
}

func githubPullRequestEvent(t *testing.T, action, owner, repo, changedLabel string, labels ...string) github.PullRequestPayload {
	t.Helper()
	labelObjects := make([]map[string]string, 0, len(labels))
	for _, l := range labels {
		labelObjects = append(labelObjects, map[string]string{"name": l})
	}
	body, err := json.Marshal(map[string]any{
		"action":       action,
		"label":        map[string]string{"name": changedLabel},
		"pull_request": map[string]any{"labels": labelObjects},
		"repository": map[string]any{
			"name":  repo,
			"url":   fmt.Sprintf("https://api.github.com/repos/%s/%s", owner, repo),
			"owner": map[string]string{"login": owner},
		},
	})
	require.NoError(t, err)
	var payload github.PullRequestPayload
	require.NoError(t, json.Unmarshal(body, &payload))
	return payload
}

// TestWebhookTemplatedPullRequestMatrixGeneratesNothing proves that matching a pull_request event against a
// matrix whose first child is an SCM provider runs no generator, and that the labelled pull request
// generator refreshes only for events that can change its parameters.
func TestWebhookTemplatedPullRequestMatrixGeneratesNothing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		desc    string
		payload func(t *testing.T) github.PullRequestPayload
		refresh bool
	}{
		{"label added", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "labeled", "aistrike-dev", "app-a", "temp-deploy", "temp-deploy")
		}, true},
		{"labelled pull request pushed", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "synchronize", "aistrike-dev", "app-a", "", "dependencies", "temp-deploy")
		}, true},
		{"labelled pull request closed", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "closed", "AIStrike-Dev", "App-A", "", "temp-deploy")
		}, true},
		{"labelled pull request reopened", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "reopened", "aistrike-dev", "app-a", "", "temp-deploy")
		}, true},
		{"label removed", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "unlabeled", "aistrike-dev", "app-a", "temp-deploy")
		}, true},
		{"another label added to a labelled pull request", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "labeled", "aistrike-dev", "app-a", "dependencies", "dependencies", "temp-deploy")
		}, true},
		{"unlabelled pull request opened (Renovate)", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "opened", "aistrike-dev", "app-a", "", "dependencies")
		}, false},
		{"unlabelled pull request pushed", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "synchronize", "aistrike-dev", "app-a", "")
		}, false},
		{"another label added", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "labeled", "aistrike-dev", "app-a", "dependencies", "dependencies")
		}, false},
		{"another label removed", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "unlabeled", "aistrike-dev", "app-a", "dependencies")
		}, false},
		{"labelled pull request in another organization", func(t *testing.T) github.PullRequestPayload {
			return githubPullRequestEvent(t, "labeled", "someone-else", "app-a", "temp-deploy", "temp-deploy")
		}, false},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()
			gens, counters := callCountingGenerators()
			h := &WebhookHandler{generators: gens}
			appSet := templatedMergeAppSet(t, "aistrike-dev")
			prInfo := getPRGeneratorInfo(test.payload(t))
			require.NotNil(t, prInfo)

			got := h.shouldRefreshMergeGenerator(appSet.Spec.Generators[0].Merge, appSet, nil, prInfo, nil)

			assert.Equal(t, test.refresh, got)
			for name, counter := range counters {
				assert.Zerof(t, counter.calls.Load(), "the webhook ran the %s generator", name)
			}
		})
	}
}

// TestWebhookTemplatedGitMatrixGeneratesNothing covers a push event against MATRIX( SCM, git '{{ .url }}' ).
func TestWebhookTemplatedGitMatrixGeneratesNothing(t *testing.T) {
	t.Parallel()
	appSet := &v1alpha1.ApplicationSet{Spec: v1alpha1.ApplicationSetSpec{
		GoTemplate: true,
		Generators: []v1alpha1.ApplicationSetGenerator{{Matrix: &v1alpha1.MatrixGenerator{
			Generators: []v1alpha1.ApplicationSetNestedGenerator{
				{SCMProvider: scmGenerator("aistrike-dev")},
				{Git: &v1alpha1.GitGenerator{RepoURL: "{{ .url }}", Revision: "environment/dev"}},
			},
		}}},
	}}
	tests := []struct {
		desc     string
		webURL   string
		revision string
		refresh  bool
	}{
		{"push to the generator's revision", "https://github.com/aistrike-dev/app-a", "environment/dev", true},
		{"push to another branch", "https://github.com/aistrike-dev/app-a", "feat/x", false},
		{"push to the revision in another organization", "https://github.com/someone-else/app-a", "environment/dev", false},
		{"push to the revision on another host", "https://gitlab.com/aistrike-dev/app-a", "environment/dev", false},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()
			gens, counters := callCountingGenerators()
			h := &WebhookHandler{generators: gens}
			var payload github.PushPayload
			payload.Ref = "refs/heads/" + test.revision
			payload.Repository.HTMLURL = test.webURL
			payload.Repository.DefaultBranch = "main"
			gitInfo := getGitGeneratorInfo(payload)
			require.NotNil(t, gitInfo)

			got := h.shouldRefreshMatrixGenerator(appSet.Spec.Generators[0].Matrix, appSet, gitInfo, nil, nil)

			assert.Equal(t, test.refresh, got)
			for name, counter := range counters {
				assert.Zerof(t, counter.calls.Load(), "the webhook ran the %s generator", name)
			}
		})
	}
}

func TestFieldMayMatch(t *testing.T) {
	t.Parallel()
	assert.True(t, fieldMayMatch("aistrike-dev", "AIStrike-Dev"))
	assert.False(t, fieldMayMatch("aistrike-dev", "other"))
	assert.True(t, fieldMayMatch("{{ .repository }}", "anything"))
	assert.True(t, fieldMayMatch("{{repository}}", "anything"))
	assert.True(t, fieldMayMatch("app-{{ .name }}", "App-A"))
	assert.False(t, fieldMayMatch("app-{{ .name }}", "web-a"))
	assert.True(t, fieldMayMatch(normalizeRepoURL("https://github.com/aistrike-dev/{{ .repository }}.git"), normalizeRepoURL("https://github.com/aistrike-dev/app-a")))
	assert.True(t, fieldMayMatch(normalizeRepoURL("git@github.com:aistrike-dev/{{ .repository }}.git"), normalizeRepoURL("https://github.com/aistrike-dev/app-a")))
	assert.False(t, fieldMayMatch(normalizeRepoURL("https://github.com/other/{{ .repository }}"), normalizeRepoURL("https://github.com/aistrike-dev/app-a")))
}

func TestSCMRepoURLPrefix(t *testing.T) {
	t.Parallel()
	prefix, ok := scmRepoURLPrefix(&v1alpha1.SCMProviderGenerator{Github: &v1alpha1.SCMProviderGeneratorGithub{Organization: "AIStrike-Dev"}})
	assert.True(t, ok)
	assert.Equal(t, "github.com/aistrike-dev/", prefix)
	prefix, ok = scmRepoURLPrefix(&v1alpha1.SCMProviderGenerator{Github: &v1alpha1.SCMProviderGeneratorGithub{Organization: "org", API: "https://ghe.example.com/api/v3"}})
	assert.True(t, ok)
	assert.Equal(t, "ghe.example.com/org/", prefix)
	prefix, ok = scmRepoURLPrefix(&v1alpha1.SCMProviderGenerator{Gitlab: &v1alpha1.SCMProviderGeneratorGitlab{Group: "group/sub"}})
	assert.True(t, ok)
	assert.Equal(t, "gitlab.com/group/sub/", prefix)
	_, ok = scmRepoURLPrefix(&v1alpha1.SCMProviderGenerator{BitbucketServer: &v1alpha1.SCMProviderGeneratorBitbucketServer{Project: "P"}})
	assert.False(t, ok)
	_, ok = scmRepoURLPrefix(nil)
	assert.False(t, ok)
}

func TestGithubLabelsMayMatch(t *testing.T) {
	t.Parallel()
	want := []string{"temp-deploy", "dev"}
	assert.True(t, githubLabelsMayMatch(nil, &prGeneratorGithubInfo{Action: "opened"}))
	assert.True(t, githubLabelsMayMatch(want, &prGeneratorGithubInfo{Action: "synchronize", Labels: []string{"dev", "temp-deploy"}}))
	assert.False(t, githubLabelsMayMatch(want, &prGeneratorGithubInfo{Action: "labeled", ChangedLabel: "temp-deploy", Labels: []string{"temp-deploy"}}))
	assert.True(t, githubLabelsMayMatch(want, &prGeneratorGithubInfo{Action: "unlabeled", ChangedLabel: "dev", Labels: []string{"temp-deploy"}}))
	assert.False(t, githubLabelsMayMatch(want, &prGeneratorGithubInfo{Action: "unlabeled", ChangedLabel: "dev", Labels: []string{}}))
	// Labels compare exactly, as the pull request generator compares them.
	assert.False(t, githubLabelsMayMatch([]string{"temp-deploy"}, &prGeneratorGithubInfo{Action: "opened", Labels: []string{"Temp-Deploy"}}))
}
