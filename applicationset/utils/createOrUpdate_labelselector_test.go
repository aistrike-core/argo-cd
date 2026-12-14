package utils

import (
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"
)

const tempDeployLabel = "platform.aistrike.com/temp-deploy"

// labelledTestApp is a Dev Application while a pull request is test-deployed: it carries the label and a test image
// that Image Updater wrote, which the ApplicationSet doesn't generate.
func labelledTestApp() *v1alpha1.Application {
	return &v1alpha1.Application{
		APIVersion: "argoproj.io/v1alpha1", Kind: "Application",
		Name: "app-a-dev", Namespace: "argocd",
		Labels: map[string]string{tempDeployLabel: "true", "app": "app-a"},
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/aistrike-dev/app-a.git",
				Path:    "k8s/environments/dev",
				Kustomize: &v1alpha1.ApplicationSourceKustomize{
					Images: []v1alpha1.KustomizeImage{"harbor.platform.aistrike.com/aistrike/app-a:test-abc1234"},
				},
			},
			Destination: v1alpha1.ApplicationDestination{Name: "ais-dev-use2", Namespace: "app-a"},
		},
	}
}

func ignoreImagesWhenLabelled() v1alpha1.ApplicationSetIgnoreDifferences {
	return v1alpha1.ApplicationSetIgnoreDifferences{{
		LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{tempDeployLabel: "true"}},
		JSONPointers:  []string{"/spec/source/kustomize/images"},
	}}
}

func createOrUpdateFrom(t *testing.T, live, generated *v1alpha1.Application, ignore v1alpha1.ApplicationSetIgnoreDifferences) (controllerutil.OperationResult, *v1alpha1.Application) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(ignore, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live.DeepCopy()).Build()
	obj := live.DeepCopy()
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		obj.Labels = generated.Labels
		return nil
	})
	require.NoError(t, err)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	return op, persisted
}

// While the ApplicationSet still generates the label, the rule applies and the test image stays.
func TestIgnoreDifferencesLabelSelectorKeepsImageWhileLabelled(t *testing.T) {
	t.Parallel()
	live := labelledTestApp()
	generated := live.DeepCopy()
	generated.Spec.Source.Kustomize = nil

	op, persisted := createOrUpdateFrom(t, live, generated, ignoreImagesWhenLabelled())

	require.Equal(t, controllerutil.OperationResultNone, op)
	require.NotNil(t, persisted.Spec.Source.Kustomize)
	require.Equal(t, live.Spec.Source.Kustomize.Images, persisted.Spec.Source.Kustomize.Images)
}

// When the label is removed, the selector is matched against the newly generated Application, which no longer has
// it, so the same reconcile drops the test image, though the live Application still carries the label.
func TestIgnoreDifferencesLabelSelectorDropsImageOnUnlabel(t *testing.T) {
	t.Parallel()
	live := labelledTestApp()
	generated := live.DeepCopy()
	generated.Spec.Source.Kustomize = nil
	delete(generated.Labels, tempDeployLabel)

	op, persisted := createOrUpdateFrom(t, live, generated, ignoreImagesWhenLabelled())

	require.Equal(t, controllerutil.OperationResultUpdated, op)
	require.NotContains(t, persisted.Labels, tempDeployLabel)
	if persisted.Spec.Source.Kustomize != nil {
		require.Empty(t, persisted.Spec.Source.Kustomize.Images, "the test image must be dropped in the same reconcile")
	}
}

// A rule without a selector still applies to every Application, beside one with a selector that doesn't match.
func TestIgnoreDifferencesRuleWithoutSelectorStillApplies(t *testing.T) {
	t.Parallel()
	live := labelledTestApp()
	live.Spec.SyncPolicy = &v1alpha1.SyncPolicy{}
	generated := live.DeepCopy()
	generated.Spec.Source.Kustomize = nil
	generated.Spec.SyncPolicy = &v1alpha1.SyncPolicy{Automated: &v1alpha1.SyncPolicyAutomated{}}
	delete(generated.Labels, tempDeployLabel)

	ignore := append(ignoreImagesWhenLabelled(), v1alpha1.ApplicationSetResourceIgnoreDifferences{
		JSONPointers: []string{"/spec/syncPolicy"},
	})
	op, persisted := createOrUpdateFrom(t, live, generated, ignore)

	require.Equal(t, controllerutil.OperationResultUpdated, op)
	require.Nil(t, persisted.Spec.SyncPolicy.Automated, "the syncPolicy rule has no selector and must still apply")
	if persisted.Spec.Source.Kustomize != nil {
		require.Empty(t, persisted.Spec.Source.Kustomize.Images)
	}
}

func TestBuildIgnoreDiffConfigRejectsAnInvalidSelector(t *testing.T) {
	t.Parallel()
	_, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{{
		LabelSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Bogus"}}},
		JSONPointers:  []string{"/spec/syncPolicy"},
	}}, normalizers.IgnoreNormalizerOpts{})
	require.Error(t, err)
}
