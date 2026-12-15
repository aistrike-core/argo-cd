package scm_provider

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	argoprojiov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// countingProvider is an SCMProviderService that counts the calls ListRepos makes on it. Each
// repository has one branch; paths lists the paths that exist in it.
type countingProvider struct {
	repos       []*Repository
	paths       map[string][]string
	listCalls   int
	branchCalls map[string]int
	pathCalls   map[string]int
}

var _ SCMProviderService = &countingProvider{}

func newCountingProvider(total int, labelled map[int][]string, paths map[string][]string) *countingProvider {
	p := &countingProvider{paths: paths, branchCalls: map[string]int{}, pathCalls: map[string]int{}}
	for i := range total {
		p.repos = append(p.repos, &Repository{
			Organization: "org",
			Repository:   fmt.Sprintf("repo-%03d", i),
			Branch:       "main",
			Labels:       labelled[i],
		})
	}
	return p
}

func (p *countingProvider) ListRepos(_ context.Context, _ string) ([]*Repository, error) {
	p.listCalls++
	return p.repos, nil
}

func (p *countingProvider) GetBranches(_ context.Context, repo *Repository) ([]*Repository, error) {
	p.branchCalls[repo.Repository]++
	return []*Repository{{
		Organization: repo.Organization,
		Repository:   repo.Repository,
		Branch:       repo.Branch,
		SHA:          "0123456789",
		Labels:       repo.Labels,
	}}, nil
}

func (p *countingProvider) RepoHasPath(_ context.Context, repo *Repository, path string) (bool, error) {
	p.pathCalls[repo.Repository]++
	for _, existing := range p.paths[repo.Repository] {
		if existing == path {
			return true, nil
		}
	}
	return false, nil
}

func (p *countingProvider) total(calls map[string]int) int {
	n := 0
	for _, c := range calls {
		n += c
	}
	return n
}

func repoNames(repos []*Repository) []string {
	names := make([]string, 0, len(repos))
	for _, r := range repos {
		names = append(names, r.Repository)
	}
	return names
}

// TestListReposMixedFilterChecksLabelBeforeBranchCalls pins the cost of a filter that mixes a
// repo-level condition (labelMatch) with a branch-level one (pathsExist), as an ApplicationSet
// writes `{labelMatch: ^global-tools$, pathsExist: [shared/kustomization.yaml]}`. With OR
// semantics a repository whose labels don't match costs no branch and no path call: only the
// labelled repositories are read.
func TestListReposMixedFilterChecksLabelBeforeBranchCalls(t *testing.T) {
	t.Parallel()
	labelled := map[int][]string{
		3:  {"global-tools"},
		40: {"other", "global-tools"},
		77: {"global-tools"},
		90: {"applications"},
	}
	paths := map[string][]string{
		"repo-003": {"shared/kustomization.yaml"},
		"repo-040": {"shared/kustomization.yaml"},
		"repo-090": {"shared/kustomization.yaml"},
	}
	filters := []argoprojiov1alpha1.SCMProviderGeneratorFilter{{
		LabelMatch: new("^global-tools$"),
		PathsExist: []string{"shared/kustomization.yaml"},
	}}

	provider := newCountingProvider(115, labelled, paths)
	got, err := ListRepos(t.Context(), provider, filters, "", true)
	require.NoError(t, err)

	assert.Equal(t, []string{"repo-003", "repo-040"}, repoNames(got))
	assert.Equal(t, 1, provider.listCalls)
	assert.Equal(t, map[string]int{"repo-003": 1, "repo-040": 1, "repo-077": 1}, provider.branchCalls,
		"only the repositories whose label matches may cost a branch call")
	assert.Equal(t, map[string]int{"repo-003": 1, "repo-040": 1, "repo-077": 1}, provider.pathCalls,
		"only the repositories whose label matches may cost a path call")
}

// TestListReposMixedFilterLegacyReadsEveryBranch documents why the flag matters: the legacy
// evaluation types a mixed filter as a branch filter, so it reads every repository's branch and
// path before the label rules the repository out. The result is the same; only the cost differs.
func TestListReposMixedFilterLegacyReadsEveryBranch(t *testing.T) {
	t.Parallel()
	labelled := map[int][]string{3: {"global-tools"}, 77: {"global-tools"}}
	paths := map[string][]string{"repo-003": {"shared/kustomization.yaml"}}
	filters := []argoprojiov1alpha1.SCMProviderGeneratorFilter{{
		LabelMatch: new("^global-tools$"),
		PathsExist: []string{"shared/kustomization.yaml"},
	}}

	provider := newCountingProvider(115, labelled, paths)
	got, err := ListRepos(t.Context(), provider, filters, "", false)
	require.NoError(t, err)

	assert.Equal(t, []string{"repo-003"}, repoNames(got))
	assert.Equal(t, 115, provider.total(provider.branchCalls))
}

// TestListReposRepoLevelConditionsGateEveryFilter covers several filters at once with OR
// semantics: a repository is read only if at least one filter's repositoryMatch and labelMatch
// both accept it, and a filter with no repo-level condition makes every repository a candidate.
func TestListReposRepoLevelConditionsGateEveryFilter(t *testing.T) {
	t.Parallel()
	labelled := map[int][]string{1: {"applications"}, 2: {"applications"}, 5: {"tools"}}
	paths := map[string][]string{"repo-001": {"k8s/environments/dev"}, "repo-005": {"k8s"}}

	t.Run("repo-level conditions on every filter", func(t *testing.T) {
		t.Parallel()
		filters := []argoprojiov1alpha1.SCMProviderGeneratorFilter{
			{LabelMatch: new("^applications$"), PathsExist: []string{"k8s/environments/dev"}},
			{RepositoryMatch: new("^repo-00[5-6]$"), LabelMatch: new("^tools$"), PathsDoNotExist: []string{"k8s/environments/dev"}},
		}
		provider := newCountingProvider(115, labelled, paths)
		got, err := ListRepos(t.Context(), provider, filters, "", true)
		require.NoError(t, err)

		assert.Equal(t, []string{"repo-001", "repo-005"}, repoNames(got))
		assert.Equal(t, map[string]int{"repo-001": 1, "repo-002": 1, "repo-005": 1}, provider.branchCalls)
	})

	t.Run("a filter without repo-level conditions reads every repository", func(t *testing.T) {
		t.Parallel()
		filters := []argoprojiov1alpha1.SCMProviderGeneratorFilter{
			{LabelMatch: new("^applications$")},
			{PathsExist: []string{"k8s"}},
		}
		provider := newCountingProvider(115, labelled, paths)
		got, err := ListRepos(t.Context(), provider, filters, "", true)
		require.NoError(t, err)

		assert.Equal(t, []string{"repo-001", "repo-002", "repo-005"}, repoNames(got))
		assert.Equal(t, 115, provider.total(provider.branchCalls))
		// The label-only filter keeps repo-001 and repo-002 without a path call.
		assert.Equal(t, 113, provider.total(provider.pathCalls))
	})
}
