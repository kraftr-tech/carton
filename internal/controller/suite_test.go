//go:build integration

/*
Copyright 2026 Kraftr.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
)

const (
	testServerImage    = "ghcr.io/kraftr-tech/carton-server:test"
	testServerLogLevel = "debug"

	imgV1 = "ghcr.io/acme/skills/sql-review@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	imgV2 = "ghcr.io/acme/skills/sql-review@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	imgV3 = "ghcr.io/acme/skills/other@sha256:3333333333333333333333333333333333333333333333333333333333333333"

	waitTimeout  = 15 * time.Second
	waitInterval = 50 * time.Millisecond
)

var (
	k8sClient  client.Client
	testScheme *runtime.Scheme
	nsCounter  atomic.Int64
)

func TestMain(m *testing.M) {
	testScheme = runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(testScheme); err != nil {
		fmt.Fprintf(os.Stderr, "add client-go scheme: %v\n", err)
		os.Exit(1)
	}
	if err := v1alpha1.AddToScheme(testScheme); err != nil {
		fmt.Fprintf(os.Stderr, "add v1alpha1 scheme: %v\n", err)
		os.Exit(1)
	}

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	if needsImageVolumeFeatureGate(os.Getenv("ENVTEST_K8S_VERSION")) {
		env.ControlPlane.GetAPIServer().Configure().Append("feature-gates", "ImageVolume=true")
	}

	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest: %v\n", err)
		os.Exit(1)
	}

	k8sClient, err = client.New(cfg, client.Options{Scheme: testScheme})
	if err != nil {
		_ = env.Stop()
		fmt.Fprintf(os.Stderr, "create direct k8s client: %v\n", err)
		os.Exit(1)
	}

	if err := installAdmissionPolicies(context.Background(), k8sClient); err != nil {
		_ = env.Stop()
		fmt.Fprintf(os.Stderr, "install admission policies: %v\n", err)
		os.Exit(1)
	}

	managedSelector := labels.SelectorFromSet(labels.Set{
		ManagedByLabel: ManagedByValue,
	})
	pullSecretSelector := labels.SelectorFromSet(labels.Set{
		SkillPullSecretLabel: SkillPullSecretLabelValue,
	})
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 testScheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&appsv1.Deployment{}: {Label: managedSelector},
				&corev1.Service{}:    {Label: managedSelector},
				&batchv1.Job{}:       {Label: managedSelector},
				&corev1.Pod{}:        {Label: managedSelector},
				&corev1.Secret{}:     {Label: pullSecretSelector},
			},
		},
	})
	if err != nil {
		_ = env.Stop()
		fmt.Fprintf(os.Stderr, "create manager: %v\n", err)
		os.Exit(1)
	}

	recorder := mgr.GetEventRecorder("carton-operator")
	if err := (&SkillCatalogReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		Recorder:       recorder,
		ServerImage:    testServerImage,
		ServerLogLevel: testServerLogLevel,
	}).SetupWithManager(mgr); err != nil {
		_ = env.Stop()
		fmt.Fprintf(os.Stderr, "setup SkillCatalogReconciler: %v\n", err)
		os.Exit(1)
	}
	if err := (&SkillReconciler{
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
		Recorder:    recorder,
		ServerImage: testServerImage,
	}).SetupWithManager(mgr); err != nil {
		_ = env.Stop()
		fmt.Fprintf(os.Stderr, "setup SkillReconciler: %v\n", err)
		os.Exit(1)
	}
	if err := (&SkillBindingReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: recorder,
	}).SetupWithManager(mgr); err != nil {
		_ = env.Stop()
		fmt.Fprintf(os.Stderr, "setup SkillBindingReconciler: %v\n", err)
		os.Exit(1)
	}

	mgrCtx, cancelMgr := context.WithCancel(context.Background())
	mgrErrCh := make(chan error, 1)
	go func() {
		mgrErrCh <- mgr.Start(mgrCtx)
	}()

	syncCtx, cancelSync := context.WithTimeout(mgrCtx, 30*time.Second)
	synced := mgr.GetCache().WaitForCacheSync(syncCtx)
	cancelSync()
	if !synced {
		cancelMgr()
		_ = env.Stop()
		fmt.Fprintf(os.Stderr, "manager cache failed to sync\n")
		os.Exit(1)
	}

	// envtest runs neither a Job controller nor a kubelet: simulate the
	// validation pods of operator-created Jobs.
	go runFakeValidator(mgrCtx)

	code := m.Run()

	cancelMgr()
	if err := <-mgrErrCh; err != nil {
		fmt.Fprintf(os.Stderr, "manager exited with error: %v\n", err)
		code = 1
	}
	if err := env.Stop(); err != nil {
		fmt.Fprintf(os.Stderr, "stop envtest: %v\n", err)
		code = 1
	}
	os.Exit(code)
}

func needsImageVolumeFeatureGate(k8sVersion string) bool {
	return strings.HasPrefix(k8sVersion, "1.33") ||
		strings.HasPrefix(k8sVersion, "1.34") ||
		strings.HasPrefix(k8sVersion, "1.35")
}

func newTestNamespace(t *testing.T) string {
	t.Helper()
	ns := fmt.Sprintf("carton-it-%d", nsCounter.Add(1))
	obj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	if err := k8sClient.Create(context.Background(), obj); err != nil {
		t.Fatalf("create namespace %s: %v", ns, err)
	}
	return ns
}

func eventually(t *testing.T, desc string, cond func() error) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	var lastErr error
	for {
		lastErr = cond()
		if lastErr == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %v", desc, lastErr)
		}
		time.Sleep(waitInterval)
	}
}

func mustCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := k8sClient.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %T %s/%s: %v", obj, obj.GetNamespace(), obj.GetName(), err)
	}
}

func patchDeploymentStatus(
	t *testing.T,
	ns, name string,
	mutate func(*appsv1.Deployment),
) {
	t.Helper()
	var deploy appsv1.Deployment
	key := types.NamespacedName{Namespace: ns, Name: name}
	if err := k8sClient.Get(context.Background(), key, &deploy); err != nil {
		t.Fatalf("get deployment %s: %v", key, err)
	}
	before := deploy.DeepCopy()
	mutate(&deploy)
	if err := k8sClient.Status().Patch(context.Background(), &deploy, client.MergeFrom(before)); err != nil {
		t.Fatalf("patch deployment status %s: %v", key, err)
	}
}

func TestCRDValidationAndCEL(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	t.Run("Skill OpenAPI rejects mutable tag, whitespace, and invalid version chars", func(t *testing.T) {
		badSkills := map[string]*v1alpha1.Skill{
			"mutable tag": {
				ObjectMeta: metav1.ObjectMeta{Name: "bad-tag", Namespace: ns},
				Spec: v1alpha1.SkillSpec{
					Versions: []v1alpha1.SkillVersion{{Version: "1.0.0", Image: "ghcr.io/acme/skill:latest"}},
				},
			},
			"whitespace in image": {
				ObjectMeta: metav1.ObjectMeta{Name: "bad-ws", Namespace: ns},
				Spec: v1alpha1.SkillSpec{
					Versions: []v1alpha1.SkillVersion{{Version: "1.0.0", Image: "ghcr.io/acme/skill @sha256:1111111111111111111111111111111111111111111111111111111111111111"}},
				},
			},
			"invalid version chars": {
				ObjectMeta: metav1.ObjectMeta{Name: "bad-ver", Namespace: ns},
				Spec: v1alpha1.SkillSpec{
					Versions: []v1alpha1.SkillVersion{{Version: "1.0.0/bad", Image: imgV1}},
				},
			},
		}
		for name, s := range badSkills {
			if err := k8sClient.Create(ctx, s); err == nil {
				t.Errorf("%s: expected API server validation error, got nil", name)
			}
		}
	})

	t.Run("Skill CEL rejects single-step in-place image mutation but allows appending version", func(t *testing.T) {
		skill := &v1alpha1.Skill{
			ObjectMeta: metav1.ObjectMeta{Name: "immut-skill", Namespace: ns},
			Spec: v1alpha1.SkillSpec{
				Versions: []v1alpha1.SkillVersion{{Version: "1.0.0", Image: imgV1}},
			},
		}
		mustCreate(t, skill)

		// The SkillReconciler may update status concurrently, so each update
		// starts from the latest object.
		update := func(mutate func(*v1alpha1.Skill)) error {
			return retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var cur v1alpha1.Skill
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(skill), &cur); err != nil {
					return err
				}
				mutate(&cur)
				return k8sClient.Update(ctx, &cur)
			})
		}

		// Single-step in-place image mutation must fail.
		if err := update(func(s *v1alpha1.Skill) { s.Spec.Versions[0].Image = imgV2 }); !apierrors.IsInvalid(err) {
			t.Fatalf("expected Invalid CEL error on in-place image mutation, got %v", err)
		}

		// Appending a new version must succeed.
		if err := update(func(s *v1alpha1.Skill) {
			s.Spec.Versions = append(s.Spec.Versions, v1alpha1.SkillVersion{Version: "1.1.0", Image: imgV2})
		}); err != nil {
			t.Fatalf("appending version failed: %v", err)
		}
	})

	t.Run("SkillCatalog OpenAPI and CEL reject maxSkills > 50 and non-RFC-1035 names", func(t *testing.T) {
		badCatalogs := map[string]*v1alpha1.SkillCatalog{
			"maxSkills > 50": {
				ObjectMeta: metav1.ObjectMeta{Name: "valid-name", Namespace: ns},
				Spec:       v1alpha1.SkillCatalogSpec{MaxSkills: ptr.To(int32(51))},
			},
			"name with dot": {
				ObjectMeta: metav1.ObjectMeta{Name: "bad.name", Namespace: ns},
			},
			"name > 63 chars": {
				ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 64), Namespace: ns},
			},
			"name with leading digit": {
				ObjectMeta: metav1.ObjectMeta{Name: "1leading-digit", Namespace: ns},
			},
		}
		for name, c := range badCatalogs {
			if err := k8sClient.Create(ctx, c); err == nil {
				t.Errorf("%s: expected validation error, got nil", name)
			}
		}
	})

	t.Run("SkillBinding OpenAPI and CEL reject invalid version, duplicate catalogRefs, and skillRef.name mutation", func(t *testing.T) {
		badVer := &v1alpha1.SkillBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-binding-ver", Namespace: ns},
			Spec: v1alpha1.SkillBindingSpec{
				SkillRef:    v1alpha1.SkillReference{Name: "sql-review", Version: "bad/version"},
				CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}},
			},
		}
		if err := k8sClient.Create(ctx, badVer); err == nil {
			t.Error("expected validation error for invalid SkillBinding version")
		}

		dupRefs := &v1alpha1.SkillBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "dup-catalog-refs", Namespace: ns},
			Spec: v1alpha1.SkillBindingSpec{
				SkillRef:    v1alpha1.SkillReference{Name: "sql-review", Version: "1.0.0"},
				CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}, {Name: "cat-a"}},
			},
		}
		if err := k8sClient.Create(ctx, dupRefs); err == nil {
			t.Error("expected validation error for duplicate catalogRefs")
		}

		valid := &v1alpha1.SkillBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "immut-binding", Namespace: ns},
			Spec: v1alpha1.SkillBindingSpec{
				SkillRef:    v1alpha1.SkillReference{Name: "sql-review", Version: "1.0.0"},
				CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}},
			},
		}
		mustCreate(t, valid)

		// Mutating skillRef.name must fail (retry on 409 in case status reconcile races).
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var latest v1alpha1.SkillBinding
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: valid.Name}, &latest); err != nil {
				return err
			}
			latest.Spec.SkillRef.Name = "other-skill"
			return k8sClient.Update(ctx, &latest)
		})
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "skillRef.name is immutable") {
			t.Fatalf("expected Invalid CEL error for skillRef.name mutation, got %v", err)
		}

		// Mutating skillRef.version must succeed.
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var cur v1alpha1.SkillBinding
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: valid.Name}, &cur); err != nil {
				return err
			}
			cur.Spec.SkillRef.Version = "1.1.0"
			return k8sClient.Update(ctx, &cur)
		}); err != nil {
			t.Fatalf("updating skillRef.version failed: %v", err)
		}
	})
}

func TestSelectableFields(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	mustCreate(t, &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b-sql-v1", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "sql-review", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}},
		},
	})
	mustCreate(t, &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b-sql-v2", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "sql-review", Version: "1.1.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-b"}},
		},
	})
	mustCreate(t, &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b-other", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "other-skill", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}},
		},
	})

	var byName v1alpha1.SkillBindingList
	if err := k8sClient.List(ctx, &byName,
		client.InNamespace(ns),
		client.MatchingFields{"spec.skillRef.name": "sql-review"},
	); err != nil {
		t.Fatalf("list by spec.skillRef.name: %v", err)
	}
	if len(byName.Items) != 2 {
		t.Fatalf("expected 2 bindings for sql-review, got %d", len(byName.Items))
	}

	var byNameAndVer v1alpha1.SkillBindingList
	if err := k8sClient.List(ctx, &byNameAndVer,
		client.InNamespace(ns),
		client.MatchingFields{
			"spec.skillRef.name":    "sql-review",
			"spec.skillRef.version": "1.0.0",
		},
	); err != nil {
		t.Fatalf("list by spec.skillRef.name+version: %v", err)
	}
	if len(byNameAndVer.Items) != 1 || byNameAndVer.Items[0].Name != "b-sql-v1" {
		t.Fatalf("expected [b-sql-v1], got %+v", byNameAndVer.Items)
	}
}

func TestSkillCatalogWorkloadContractAndScaledToZero(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	cat := &v1alpha1.SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "data-eng", Namespace: ns},
	}
	mustCreate(t, cat)

	// Verify 0-skill catalog Deployment and Service contract.
	var deploy appsv1.Deployment
	eventually(t, "Deployment created", func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "data-eng"}, &deploy)
	})

	if deploy.Labels[ManagedByLabel] != ManagedByValue {
		t.Errorf("Deployment label %s = %q, want %q", ManagedByLabel, deploy.Labels[ManagedByLabel], ManagedByValue)
	}
	if !metav1.IsControlledBy(&deploy, cat) {
		t.Errorf("Deployment missing controller OwnerReference to SkillCatalog")
	}
	if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 1 {
		t.Fatalf("Deployment replicas = %v, want 1", deploy.Spec.Replicas)
	}
	if deploy.Spec.Strategy.RollingUpdate == nil ||
		deploy.Spec.Strategy.RollingUpdate.MaxUnavailable.IntVal != 0 ||
		deploy.Spec.Strategy.RollingUpdate.MaxSurge.IntVal != 1 {
		t.Errorf("unexpected rolling update strategy: %+v", deploy.Spec.Strategy)
	}
	if deploy.Spec.ProgressDeadlineSeconds == nil || *deploy.Spec.ProgressDeadlineSeconds != 120 {
		t.Errorf("ProgressDeadlineSeconds = %v, want 120", deploy.Spec.ProgressDeadlineSeconds)
	}

	podSpec := deploy.Spec.Template.Spec
	if podSpec.AutomountServiceAccountToken == nil || *podSpec.AutomountServiceAccountToken {
		t.Errorf("AutomountServiceAccountToken must be false")
	}
	if podSpec.TerminationGracePeriodSeconds == nil || *podSpec.TerminationGracePeriodSeconds != 30 {
		t.Errorf("TerminationGracePeriodSeconds = %v, want 30", podSpec.TerminationGracePeriodSeconds)
	}
	if podSpec.SecurityContext == nil ||
		podSpec.SecurityContext.RunAsNonRoot == nil || !*podSpec.SecurityContext.RunAsNonRoot ||
		podSpec.SecurityContext.RunAsUser == nil || *podSpec.SecurityContext.RunAsUser != 65532 ||
		podSpec.SecurityContext.RunAsGroup == nil || *podSpec.SecurityContext.RunAsGroup != 65532 ||
		podSpec.SecurityContext.SeccompProfile == nil ||
		podSpec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("unexpected Pod SecurityContext: %+v", podSpec.SecurityContext)
	}
	if len(podSpec.Volumes) != 0 {
		t.Errorf("expected 0 volumes for empty catalog, got %d", len(podSpec.Volumes))
	}

	if len(podSpec.Containers) != 1 {
		t.Fatalf("expected 1 container, got %d", len(podSpec.Containers))
	}
	c := podSpec.Containers[0]
	if c.Image != testServerImage {
		t.Errorf("container image = %q, want %q", c.Image, testServerImage)
	}
	if c.SecurityContext == nil ||
		c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation ||
		c.SecurityContext.ReadOnlyRootFilesystem == nil || !*c.SecurityContext.ReadOnlyRootFilesystem ||
		c.SecurityContext.Capabilities == nil || len(c.SecurityContext.Capabilities.Drop) != 1 || c.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Errorf("unexpected container SecurityContext: %+v", c.SecurityContext)
	}
	if c.Lifecycle == nil || c.Lifecycle.PreStop == nil || c.Lifecycle.PreStop.Sleep == nil || c.Lifecycle.PreStop.Sleep.Seconds != 5 {
		t.Errorf("unexpected preStop lifecycle: %+v", c.Lifecycle)
	}
	if c.StartupProbe != nil {
		t.Errorf("StartupProbe must be nil, got %+v", c.StartupProbe)
	}
	if c.LivenessProbe == nil || c.LivenessProbe.HTTPGet == nil || c.LivenessProbe.HTTPGet.Path != "/healthz" || c.LivenessProbe.HTTPGet.Port.IntVal != 9090 {
		t.Errorf("unexpected LivenessProbe: %+v", c.LivenessProbe)
	}
	if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet == nil || c.ReadinessProbe.HTTPGet.Path != "/readyz" || c.ReadinessProbe.HTTPGet.Port.IntVal != 9090 {
		t.Errorf("unexpected ReadinessProbe: %+v", c.ReadinessProbe)
	}
	if gotMem := c.Resources.Requests.Memory().String(); gotMem != "64Mi" {
		t.Errorf("default memory request = %s, want 64Mi", gotMem)
	}
	if gotMemLim := c.Resources.Limits.Memory().String(); gotMemLim != "512Mi" {
		t.Errorf("default memory limit = %s, want 512Mi", gotMemLim)
	}

	// Verify Service exposes only :8080 (ClusterIP) and has OwnerReference + managed-by label.
	var svc corev1.Service
	eventually(t, "Service created", func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "data-eng"}, &svc)
	})
	if svc.Labels[ManagedByLabel] != ManagedByValue {
		t.Errorf("Service label %s = %q, want %q", ManagedByLabel, svc.Labels[ManagedByLabel], ManagedByValue)
	}
	if !metav1.IsControlledBy(&svc, cat) {
		t.Errorf("Service missing controller OwnerReference to SkillCatalog")
	}
	if svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("Service type = %s, want ClusterIP", svc.Spec.Type)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8080 {
		t.Errorf("Service must expose only port 8080, got %+v", svc.Spec.Ports)
	}

	// Verify initial catalog status is Progressing / Nominal.
	eventually(t, "SkillCatalog initial status", func() error {
		var latest v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "data-eng"}, &latest); err != nil {
			return err
		}
		wantEndpoint := fmt.Sprintf("http://data-eng.%s.svc.cluster.local:8080/mcp", ns)
		if latest.Status.Endpoint != wantEndpoint {
			return fmt.Errorf("endpoint = %q, want %q", latest.Status.Endpoint, wantEndpoint)
		}
		ready := apimeta.FindStatusCondition(latest.Status.Conditions, ConditionReady)
		degraded := apimeta.FindStatusCondition(latest.Status.Conditions, ConditionDegraded)
		if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != reasonProgressing {
			return fmt.Errorf("ready = %+v", ready)
		}
		if degraded == nil || degraded.Status != metav1.ConditionFalse || degraded.Reason != reasonNominal {
			return fmt.Errorf("degraded = %+v", degraded)
		}
		return nil
	})

	// Patch Deployment.status to simulate healthy rollout -> Ready=True/Available.
	patchDeploymentStatus(t, ns, "data-eng", func(d *appsv1.Deployment) {
		d.Status.ObservedGeneration = d.Generation
		d.Status.Replicas = 1
		d.Status.UpdatedReplicas = 1
		d.Status.ReadyReplicas = 1
		d.Status.AvailableReplicas = 1
	})

	eventually(t, "SkillCatalog Available", func() error {
		var latest v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "data-eng"}, &latest); err != nil {
			return err
		}
		ready := apimeta.FindStatusCondition(latest.Status.Conditions, ConditionReady)
		if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != reasonAvailable {
			return fmt.Errorf("ready = %+v", ready)
		}
		if latest.Status.ReadyReplicas != 1 {
			return fmt.Errorf("readyReplicas = %d, want 1", latest.Status.ReadyReplicas)
		}
		return nil
	})

	// Scale to zero and verify Ready=True/ScaledToZero + resource/secret overrides.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var latestCat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "data-eng"}, &latestCat); err != nil {
			return err
		}
		latestCat.Spec.Replicas = ptr.To(int32(0))
		latestCat.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "ghcr-creds"}}
		latestCat.Spec.Server = &v1alpha1.ServerConfig{
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
		}
		return k8sClient.Update(ctx, &latestCat)
	}); err != nil {
		t.Fatalf("update SkillCatalog: %v", err)
	}

	eventually(t, "Deployment scaled to 0 with overrides", func() error {
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "data-eng"}, &d); err != nil {
			return err
		}
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 0 {
			return fmt.Errorf("replicas = %v", d.Spec.Replicas)
		}
		if len(d.Spec.Template.Spec.ImagePullSecrets) != 1 || d.Spec.Template.Spec.ImagePullSecrets[0].Name != "ghcr-creds" {
			return fmt.Errorf("imagePullSecrets = %+v", d.Spec.Template.Spec.ImagePullSecrets)
		}
		res := d.Spec.Template.Spec.Containers[0].Resources
		if res.Requests.Memory().String() != "128Mi" || len(res.Limits) != 0 {
			return fmt.Errorf("resources = %+v, want only 128Mi request", res)
		}
		return nil
	})

	patchDeploymentStatus(t, ns, "data-eng", func(d *appsv1.Deployment) {
		d.Status.ObservedGeneration = d.Generation
		d.Status.Replicas = 0
		d.Status.UpdatedReplicas = 0
		d.Status.ReadyReplicas = 0
		d.Status.AvailableReplicas = 0
	})

	eventually(t, "SkillCatalog ScaledToZero", func() error {
		var latest v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "data-eng"}, &latest); err != nil {
			return err
		}
		ready := apimeta.FindStatusCondition(latest.Status.Conditions, ConditionReady)
		if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != reasonScaledToZero {
			return fmt.Errorf("ready = %+v", ready)
		}
		return nil
	})
}

func TestSkillBindingUpgradeAndCatalogRefRemoval(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "sql-review", Namespace: ns},
		Spec: v1alpha1.SkillSpec{
			Versions: []v1alpha1.SkillVersion{
				{Version: "1.0.0", Image: imgV1},
				{Version: "1.1.0", Image: imgV2},
			},
		},
	})
	mustCreate(t, &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "cat-a", Namespace: ns}})
	mustCreate(t, &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "cat-b", Namespace: ns}})
	mustCreate(t, &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bind-sql", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef: v1alpha1.SkillReference{Name: "sql-review", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{
				{Name: "cat-b"},
				{Name: "cat-a"},
			},
		},
	})

	// Verify both catalogs mount 1.0.0 with ImageVolumeSource + IfNotPresent and binding is 2/2 AllBound.
	for _, catName := range []string{"cat-a", "cat-b"} {
		eventually(t, catName+" mounts sql-review@1.0.0", func() error {
			var d appsv1.Deployment
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: catName}, &d); err != nil {
				return err
			}
			vols := d.Spec.Template.Spec.Volumes
			mounts := d.Spec.Template.Spec.Containers[0].VolumeMounts
			if len(vols) != 1 || vols[0].Image == nil ||
				vols[0].Name != VolumeNameForSkill("sql-review") ||
				vols[0].Image.Reference != imgV1 ||
				vols[0].Image.PullPolicy != corev1.PullIfNotPresent {
				return fmt.Errorf("volumes = %+v", vols)
			}
			if len(mounts) != 1 || mounts[0].MountPath != "/skills/sql-review" || !mounts[0].ReadOnly {
				return fmt.Errorf("mounts = %+v", mounts)
			}
			return nil
		})
	}

	eventually(t, "SkillBinding 2/2 AllBound", func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "bind-sql"}, &b); err != nil {
			return err
		}
		ready := apimeta.FindStatusCondition(b.Status.Conditions, ConditionReady)
		if b.Status.BoundTargets != "2/2" || ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != reasonAllBound {
			return fmt.Errorf("binding status = %+v", b.Status)
		}
		if len(b.Status.CatalogStatuses) != 2 ||
			b.Status.CatalogStatuses[0].Name != "cat-a" || b.Status.CatalogStatuses[0].State != StateBound ||
			b.Status.CatalogStatuses[1].Name != "cat-b" || b.Status.CatalogStatuses[1].State != StateBound {
			return fmt.Errorf("catalogStatuses = %+v", b.Status.CatalogStatuses)
		}
		return nil
	})

	// Verify direct evaluateTarget during an in-place upgrade reports Pending (never self-VersionConflict).
	var bindingBeforeUpgrade v1alpha1.SkillBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "bind-sql"}, &bindingBeforeUpgrade); err != nil {
		t.Fatal(err)
	}
	probed := bindingBeforeUpgrade.DeepCopy()
	probed.Spec.SkillRef.Version = "1.1.0"
	reconciler := &SkillBindingReconciler{Client: k8sClient, Scheme: testScheme}
	cs, err := reconciler.evaluateTarget(ctx, probed, "cat-a", true, true, nil,
		&v1alpha1.SkillVersionStatus{Version: "1.1.0", State: SkillVersionValidated, SkillName: "sql-review"})
	if err != nil {
		t.Fatalf("evaluateTarget: %v", err)
	}
	if cs.State != StatePending || cs.Reason != reasonAwaitingCatalogReconcile {
		t.Fatalf("expected Pending/AwaitingCatalogReconcile during in-place upgrade, got %+v", cs)
	}

	// Perform actual in-place upgrade from 1.0.0 -> 1.1.0.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "bind-sql"}, &cur); err != nil {
			return err
		}
		cur.Spec.SkillRef.Version = "1.1.0"
		return k8sClient.Update(ctx, &cur)
	}); err != nil {
		t.Fatalf("update SkillBinding version: %v", err)
	}

	eventually(t, "cat-a upgraded to 1.1.0", func() error {
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-a"}, &d); err != nil {
			return err
		}
		vols := d.Spec.Template.Spec.Volumes
		if len(vols) != 1 || vols[0].Image == nil || vols[0].Image.Reference != imgV2 {
			return fmt.Errorf("volumes = %+v", vols)
		}
		return nil
	})
	eventually(t, "SkillBinding Bound at 1.1.0", func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "bind-sql"}, &b); err != nil {
			return err
		}
		if b.Status.ObservedGeneration != b.Generation || b.Status.BoundTargets != "2/2" {
			return fmt.Errorf("status = %+v (gen %d)", b.Status, b.Generation)
		}
		return nil
	})

	// Remove cat-b from catalogRefs and verify its Deployment unmounts the volume.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "bind-sql"}, &cur); err != nil {
			return err
		}
		cur.Spec.CatalogRefs = []v1alpha1.CatalogReference{{Name: "cat-a"}}
		return k8sClient.Update(ctx, &cur)
	}); err != nil {
		t.Fatalf("remove cat-b from catalogRefs: %v", err)
	}

	eventually(t, "cat-b unmounts volume", func() error {
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-b"}, &d); err != nil {
			return err
		}
		if len(d.Spec.Template.Spec.Volumes) != 0 || len(d.Spec.Template.Spec.Containers[0].VolumeMounts) != 0 {
			return fmt.Errorf("cat-b still has mounts: %+v", d.Spec.Template.Spec.Volumes)
		}
		var cat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-b"}, &cat); err != nil {
			return err
		}
		if cat.Status.BoundSkillCount != 0 || len(cat.Status.BoundSkills) != 0 {
			return fmt.Errorf("cat-b status still shows bound skills: %+v", cat.Status)
		}
		return nil
	})
}

func TestDuplicateBindingsAndVersionConflictRecovery(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "sql-review", Namespace: ns},
		Spec: v1alpha1.SkillSpec{
			Versions: []v1alpha1.SkillVersion{
				{Version: "1.0.0", Image: imgV1},
				{Version: "1.1.0", Image: imgV2},
			},
		},
	})
	mustCreate(t, &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "cat-a", Namespace: ns}})

	b1 := &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "a-primary", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "sql-review", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}},
		},
	}
	mustCreate(t, b1)

	// Duplicate binding to same version -> idempotent union.
	bDup := &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b-duplicate", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "sql-review", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}},
		},
	}
	mustCreate(t, bDup)

	eventually(t, "idempotent duplicate union", func() error {
		var cat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-a"}, &cat); err != nil {
			return err
		}
		if cat.Status.BoundSkillCount != 1 || len(cat.Status.BoundSkills) != 1 || cat.Status.BoundSkills[0].SourceBinding != "a-primary" {
			return fmt.Errorf("cat boundSkills = %+v", cat.Status.BoundSkills)
		}
		var dup v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-duplicate"}, &dup); err != nil {
			return err
		}
		if dup.Status.BoundTargets != "1/1" {
			return fmt.Errorf("b-duplicate status = %+v", dup.Status)
		}
		return nil
	})

	// Create conflicting binding at 1.1.0.
	bConflict := &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "c-conflict", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "sql-review", Version: "1.1.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}},
		},
	}
	mustCreate(t, bConflict)

	eventually(t, "VersionConflict surfaced on catalog and losing binding", func() error {
		var cat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-a"}, &cat); err != nil {
			return err
		}
		deg := apimeta.FindStatusCondition(cat.Status.Conditions, ConditionDegraded)
		if deg == nil || deg.Status != metav1.ConditionTrue || deg.Reason != reasonVersionConflict {
			return fmt.Errorf("cat degraded = %+v", deg)
		}
		var losing v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "c-conflict"}, &losing); err != nil {
			return err
		}
		if len(losing.Status.CatalogStatuses) != 1 ||
			losing.Status.CatalogStatuses[0].State != StateVersionConflict ||
			!strings.Contains(losing.Status.CatalogStatuses[0].Message, "a-primary") {
			return fmt.Errorf("losing binding status = %+v", losing.Status)
		}
		return nil
	})

	// Verify events.k8s.io/v1 Events emitted for catalog conflict and binding states (and Pending suppressed).
	eventually(t, "events.k8s.io/v1 Events recorded", func() error {
		var evList eventsv1.EventList
		if err := k8sClient.List(ctx, &evList, client.InNamespace(ns)); err != nil {
			return err
		}
		var hasCatConflict, hasBindMounted, hasBindConflict bool
		for _, ev := range evList.Items {
			if ev.Reason == reasonAwaitingCatalogReconcile {
				return fmt.Errorf("unexpected Pending event emitted: %+v", ev)
			}
			if ev.Regarding.Kind == "SkillCatalog" && ev.Regarding.Name == "cat-a" &&
				ev.Type == corev1.EventTypeWarning && ev.Reason == reasonVersionConflict {
				hasCatConflict = true
			}
			if ev.Regarding.Kind == "SkillBinding" && ev.Regarding.Name == "a-primary" &&
				ev.Type == corev1.EventTypeNormal && ev.Reason == reasonMounted {
				hasBindMounted = true
			}
			if ev.Regarding.Kind == "SkillBinding" && ev.Regarding.Name == "c-conflict" &&
				ev.Type == corev1.EventTypeWarning && ev.Reason == reasonConflictingVersionBound {
				hasBindConflict = true
			}
		}
		if !hasCatConflict || !hasBindMounted || !hasBindConflict {
			return fmt.Errorf("events missing: catConflict=%v bindMounted=%v bindConflict=%v",
				hasCatConflict, hasBindMounted, hasBindConflict)
		}
		return nil
	})

	// Delete both 1.0.0 bindings -> c-conflict transitions from VersionConflict to Bound.
	if err := k8sClient.Delete(ctx, b1); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(ctx, bDup); err != nil {
		t.Fatal(err)
	}

	eventually(t, "c-conflict transitions to Bound", func() error {
		var winning v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "c-conflict"}, &winning); err != nil {
			return err
		}
		ready := apimeta.FindStatusCondition(winning.Status.Conditions, ConditionReady)
		if winning.Status.BoundTargets != "1/1" || ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != reasonAllBound {
			return fmt.Errorf("winning binding status = %+v", winning.Status)
		}
		var cat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-a"}, &cat); err != nil {
			return err
		}
		deg := apimeta.FindStatusCondition(cat.Status.Conditions, ConditionDegraded)
		if deg == nil || deg.Status != metav1.ConditionFalse || deg.Reason != reasonNominal {
			return fmt.Errorf("cat degraded = %+v", deg)
		}
		if len(cat.Status.BoundSkills) != 1 || cat.Status.BoundSkills[0].Version != "1.1.0" {
			return fmt.Errorf("cat boundSkills = %+v", cat.Status.BoundSkills)
		}
		return nil
	})
}

func TestBindingErrorStatesPartialBindingAndVersionRemoval(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	skill := &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "sql-review", Namespace: ns},
		Spec: v1alpha1.SkillSpec{
			Versions: []v1alpha1.SkillVersion{
				{Version: "1.0.0", Image: imgV1},
				{Version: "1.1.0", Image: imgV2},
			},
		},
	}
	mustCreate(t, skill)
	mustCreate(t, &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "cat-a", Namespace: ns}})

	// SkillNotFound.
	mustCreate(t, &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b-no-skill", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "ghost", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat-a"}},
		},
	})
	eventually(t, "SkillNotFound", func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-no-skill"}, &b); err != nil {
			return err
		}
		ready := apimeta.FindStatusCondition(b.Status.Conditions, ConditionReady)
		if len(b.Status.CatalogStatuses) != 1 || b.Status.CatalogStatuses[0].State != StateSkillNotFound ||
			ready == nil || ready.Reason != reasonUnbound {
			return fmt.Errorf("status = %+v", b.Status)
		}
		return nil
	})

	// PartialBinding (cat-a Bound, cat-missing CatalogNotFound).
	mustCreate(t, &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b-partial", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef: v1alpha1.SkillReference{Name: "sql-review", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{
				{Name: "cat-a"},
				{Name: "cat-missing"},
			},
		},
	})
	eventually(t, "PartialBinding 1/2", func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-partial"}, &b); err != nil {
			return err
		}
		ready := apimeta.FindStatusCondition(b.Status.Conditions, ConditionReady)
		if b.Status.BoundTargets != "1/2" || ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != reasonPartialBinding {
			return fmt.Errorf("status = %+v", b.Status)
		}
		if len(b.Status.CatalogStatuses) != 2 ||
			b.Status.CatalogStatuses[0].State != StateBound ||
			b.Status.CatalogStatuses[1].State != StateCatalogNotFound {
			return fmt.Errorf("catalogStatuses = %+v", b.Status.CatalogStatuses)
		}
		return nil
	})

	// Remove version 1.0.0 from Skill (admission rejects this in a cluster;
	// here it stands for a race) -> binding becomes VersionNotFound, cat-a
	// keeps serving the mounted version and marks UnresolvedBindings.
	var latestSkill v1alpha1.Skill
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "sql-review"}, &latestSkill); err != nil {
		t.Fatal(err)
	}
	latestSkill.Spec.Versions = []v1alpha1.SkillVersion{{Version: "1.1.0", Image: imgV2}}
	if err := k8sClient.Update(ctx, &latestSkill); err != nil {
		t.Fatalf("prune 1.0.0 from Skill: %v", err)
	}

	eventually(t, "VersionNotFound with the mounted version retained", func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-partial"}, &b); err != nil {
			return err
		}
		if len(b.Status.CatalogStatuses) != 2 ||
			b.Status.CatalogStatuses[0].State != StateVersionNotFound ||
			!strings.Contains(b.Status.CatalogStatuses[0].Message, "catalog cat-a keeps serving sql-review@1.0.0") ||
			b.Status.CatalogStatuses[1].State != StateVersionNotFound {
			return fmt.Errorf("b-partial status = %+v", b.Status)
		}
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-a"}, &d); err != nil {
			return err
		}
		if vols := d.Spec.Template.Spec.Volumes; len(vols) != 1 || vols[0].Image.Reference != imgV1 {
			return fmt.Errorf("cat-a Deployment volumes = %+v", vols)
		}
		var cat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-a"}, &cat); err != nil {
			return err
		}
		if len(cat.Status.BoundSkills) != 1 || !cat.Status.BoundSkills[0].Retained ||
			cat.Status.BoundSkills[0].RetainedReason != StateVersionNotFound {
			return fmt.Errorf("cat-a boundSkills = %+v", cat.Status.BoundSkills)
		}
		deg := apimeta.FindStatusCondition(cat.Status.Conditions, ConditionDegraded)
		if deg == nil || deg.Status != metav1.ConditionTrue || deg.Reason != reasonUnresolvedBindings ||
			!strings.Contains(deg.Message, "still serving previous versions: sql-review@1.0.0 from b-partial (VersionNotFound)") {
			return fmt.Errorf("cat-a degraded = %+v", deg)
		}
		return nil
	})

	// Moving the binding to an existing version resolves it.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-partial"}, &b); err != nil {
			return err
		}
		b.Spec.SkillRef.Version = "1.1.0"
		return k8sClient.Update(ctx, &b)
	}); err != nil {
		t.Fatalf("move b-partial to 1.1.0: %v", err)
	}
	eventually(t, "1.1.0 mounted", func() error {
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-a"}, &d); err != nil {
			return err
		}
		if vols := d.Spec.Template.Spec.Volumes; len(vols) != 1 || vols[0].Image.Reference != imgV2 {
			return fmt.Errorf("cat-a Deployment volumes = %+v", vols)
		}
		return nil
	})

	// Deleting the binding is explicit: the skill is unmounted.
	if err := k8sClient.Delete(ctx, &v1alpha1.SkillBinding{ObjectMeta: metav1.ObjectMeta{Name: "b-partial", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "volume removed after unbinding", func() error {
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat-a"}, &d); err != nil {
			return err
		}
		if len(d.Spec.Template.Spec.Volumes) != 0 {
			return fmt.Errorf("cat-a Deployment volumes = %+v", d.Spec.Template.Spec.Volumes)
		}
		return nil
	})
}

func TestDegradedPrecedenceRolloutStalledAndDeletion(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "skill-a", Namespace: ns},
		Spec: v1alpha1.SkillSpec{
			Versions: []v1alpha1.SkillVersion{
				{Version: "1.0.0", Image: imgV1},
				{Version: "1.1.0", Image: imgV2},
			},
		},
	})
	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "skill-b", Namespace: ns},
		Spec: v1alpha1.SkillSpec{
			Versions: []v1alpha1.SkillVersion{{Version: "1.0.0", Image: imgV3}},
		},
	})
	cat := &v1alpha1.SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "cap-one", Namespace: ns},
		Spec:       v1alpha1.SkillCatalogSpec{MaxSkills: ptr.To(int32(1))},
	}
	mustCreate(t, cat)

	// 1. Primary accepted skill.
	bPrimary := &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b1-primary", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "skill-a", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cap-one"}},
		},
	}
	mustCreate(t, bPrimary)

	// Wait until b1-primary is bound so b2-overflow and b3-conflict get later timestamps/names.
	eventually(t, "b1-primary bound", func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b1-primary"}, &b); err != nil {
			return err
		}
		if b.Status.BoundTargets != "1/1" {
			return fmt.Errorf("status = %+v", b.Status)
		}
		return nil
	})

	// 2. Unresolved binding (missing skill).
	bMissing := &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b2-missing", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "does-not-exist", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cap-one"}},
		},
	}
	mustCreate(t, bMissing)

	// 3. Overflowing binding (maxSkills: 1 already used by skill-a).
	bOverflow := &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b3-overflow", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "skill-b", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cap-one"}},
		},
	}
	mustCreate(t, bOverflow)

	// 4. Conflicting binding for skill-a.
	bConflict := &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b4-conflict", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "skill-a", Version: "1.1.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "cap-one"}},
		},
	}
	mustCreate(t, bConflict)

	// Verify MaxSkillsExceeded on b3-overflow.
	eventually(t, "b3-overflow MaxSkillsExceeded", func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b3-overflow"}, &b); err != nil {
			return err
		}
		if len(b.Status.CatalogStatuses) != 1 || b.Status.CatalogStatuses[0].State != StateMaxSkillsExceeded {
			return fmt.Errorf("status = %+v", b.Status)
		}
		return nil
	})

	// 5. Patch Deployment Progressing=False/ProgressDeadlineExceeded -> RolloutStalled wins.
	patchDeploymentStatus(t, ns, "cap-one", func(d *appsv1.Deployment) {
		d.Status.Conditions = []appsv1.DeploymentCondition{
			{
				Type:               appsv1.DeploymentProgressing,
				Status:             corev1.ConditionFalse,
				Reason:             "ProgressDeadlineExceeded",
				Message:            "ReplicaSet has timed out progressing.",
				LastUpdateTime:     metav1.Now(),
				LastTransitionTime: metav1.Now(),
			},
		}
	})

	checkDegraded := func(wantStatus metav1.ConditionStatus, wantReason string) {
		t.Helper()
		eventually(t, "Degraded="+string(wantStatus)+"/"+wantReason, func() error {
			var c v1alpha1.SkillCatalog
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cap-one"}, &c); err != nil {
				return err
			}
			deg := apimeta.FindStatusCondition(c.Status.Conditions, ConditionDegraded)
			if deg == nil || deg.Status != wantStatus || deg.Reason != wantReason {
				return fmt.Errorf("degraded = %+v", deg)
			}
			return nil
		})
	}

	// Precedence 1: RolloutStalled beats VersionConflict, MaxSkillsExceeded, UnresolvedBindings.
	checkDegraded(metav1.ConditionTrue, reasonRolloutStalled)

	// Clear RolloutStalled -> Precedence 2: VersionConflict.
	patchDeploymentStatus(t, ns, "cap-one", func(d *appsv1.Deployment) {
		d.Status.Conditions = []appsv1.DeploymentCondition{
			{
				Type:               appsv1.DeploymentProgressing,
				Status:             corev1.ConditionTrue,
				Reason:             "NewReplicaSetAvailable",
				LastUpdateTime:     metav1.Now(),
				LastTransitionTime: metav1.Now(),
			},
		}
	})
	checkDegraded(metav1.ConditionTrue, reasonVersionConflict)

	// Remove VersionConflict -> Precedence 3: MaxSkillsExceeded.
	if err := k8sClient.Delete(ctx, bConflict); err != nil {
		t.Fatal(err)
	}
	checkDegraded(metav1.ConditionTrue, reasonMaxSkillsExceeded)

	// Remove MaxSkillsExceeded -> Precedence 4: UnresolvedBindings.
	if err := k8sClient.Delete(ctx, bOverflow); err != nil {
		t.Fatal(err)
	}
	checkDegraded(metav1.ConditionTrue, reasonUnresolvedBindings)

	// Remove UnresolvedBindings -> Nominal.
	if err := k8sClient.Delete(ctx, bMissing); err != nil {
		t.Fatal(err)
	}
	checkDegraded(metav1.ConditionFalse, reasonNominal)

	// Verify CR deletion succeeds immediately with no finalizer deadlocks.
	if err := k8sClient.Delete(ctx, bPrimary); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(ctx, cat); err != nil {
		t.Fatal(err)
	}
	eventually(t, "CRs deleted cleanly", func() error {
		var c v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cap-one"}, &c); !apierrors.IsNotFound(err) {
			return fmt.Errorf("SkillCatalog still exists: %v", err)
		}
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b1-primary"}, &b); !apierrors.IsNotFound(err) {
			return fmt.Errorf("SkillBinding still exists: %v", err)
		}
		return nil
	})
}

func TestSkillPullSecretsProjectionAndCredentialGate(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	pullSecret := func(name, registry string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				Labels:    map[string]string{SkillPullSecretLabel: SkillPullSecretLabelValue},
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: []byte(`{"auths":{"` + registry + `":{"auth":"dXNlcjpwYXNz"}}}`),
			},
		}
	}
	mustCreate(t, pullSecret("ghcr-creds", "ghcr.io"))
	mustCreate(t, pullSecret("wrong-creds", "quay.io"))

	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "sql-review", Namespace: ns},
		Spec: v1alpha1.SkillSpec{
			Versions:         []v1alpha1.SkillVersion{{Version: "1.0.0", Image: imgV1}},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "ghcr-creds"}},
		},
	})
	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ns},
		Spec: v1alpha1.SkillSpec{
			Versions:         []v1alpha1.SkillVersion{{Version: "1.0.0", Image: imgV3}},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "wrong-creds"}},
		},
	})
	mustCreate(t, &v1alpha1.SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "cat", Namespace: ns},
		Spec: v1alpha1.SkillCatalogSpec{
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "catalog-creds"}},
		},
	})
	for _, b := range []struct{ name, skill string }{{"b-sql", "sql-review"}, {"b-other", "other"}} {
		mustCreate(t, &v1alpha1.SkillBinding{
			ObjectMeta: metav1.ObjectMeta{Name: b.name, Namespace: ns},
			Spec: v1alpha1.SkillBindingSpec{
				SkillRef:    v1alpha1.SkillReference{Name: b.skill, Version: "1.0.0"},
				CatalogRefs: []v1alpha1.CatalogReference{{Name: "cat"}},
			},
		})
	}

	pullSecretNames := func(d *appsv1.Deployment) []string {
		var names []string
		for _, ref := range d.Spec.Template.Spec.ImagePullSecrets {
			names = append(names, ref.Name)
		}
		return names
	}

	// The covered skill is mounted with its Secret; the uncovered one is gated
	// out without blocking the catalog.
	eventually(t, "credential gate excludes uncovered skill", func() error {
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat"}, &d); err != nil {
			return err
		}
		if got := strings.Join(pullSecretNames(&d), ","); got != "catalog-creds,ghcr-creds" {
			return fmt.Errorf("imagePullSecrets = %s", got)
		}
		if len(d.Spec.Template.Spec.Volumes) != 1 || d.Spec.Template.Spec.Volumes[0].Image.Reference != imgV1 {
			return fmt.Errorf("volumes = %+v", d.Spec.Template.Spec.Volumes)
		}

		var cat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat"}, &cat); err != nil {
			return err
		}
		deg := apimeta.FindStatusCondition(cat.Status.Conditions, ConditionDegraded)
		if deg == nil || deg.Status != metav1.ConditionTrue || deg.Reason != reasonMissingPullCreds ||
			!strings.Contains(deg.Message, "other@1.0.0 from b-other") {
			return fmt.Errorf("degraded = %+v", deg)
		}

		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-other"}, &b); err != nil {
			return err
		}
		if len(b.Status.CatalogStatuses) != 1 ||
			b.Status.CatalogStatuses[0].State != StateMissingPullCredentials ||
			b.Status.CatalogStatuses[0].Reason != reasonPullSecretMismatch ||
			!strings.Contains(b.Status.CatalogStatuses[0].Message, "registry ghcr.io") {
			return fmt.Errorf("b-other status = %+v", b.Status)
		}
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-sql"}, &b); err != nil {
			return err
		}
		if len(b.Status.CatalogStatuses) != 1 || b.Status.CatalogStatuses[0].State != StateBound {
			return fmt.Errorf("b-sql status = %+v", b.Status)
		}
		return nil
	})

	// Fixing the Secret alone (no Skill or binding change) must re-admit the skill.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var s corev1.Secret
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "wrong-creds"}, &s); err != nil {
			return err
		}
		s.Data[corev1.DockerConfigJsonKey] = []byte(`{"auths":{"ghcr.io/acme":{"auth":"dXNlcjpwYXNz"}}}`)
		return k8sClient.Update(ctx, &s)
	}); err != nil {
		t.Fatalf("update wrong-creds: %v", err)
	}

	eventually(t, "fixed Secret re-admits skill", func() error {
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat"}, &d); err != nil {
			return err
		}
		if got := strings.Join(pullSecretNames(&d), ","); got != "catalog-creds,ghcr-creds,wrong-creds" {
			return fmt.Errorf("imagePullSecrets = %s", got)
		}
		if len(d.Spec.Template.Spec.Volumes) != 2 {
			return fmt.Errorf("volumes = %+v", d.Spec.Template.Spec.Volumes)
		}
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-other"}, &b); err != nil {
			return err
		}
		if len(b.Status.CatalogStatuses) != 1 || b.Status.CatalogStatuses[0].State != StateBound {
			return fmt.Errorf("b-other status = %+v", b.Status)
		}
		var cat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "cat"}, &cat); err != nil {
			return err
		}
		if deg := apimeta.FindStatusCondition(cat.Status.Conditions, ConditionDegraded); deg == nil || deg.Reason == reasonMissingPullCreds {
			return fmt.Errorf("degraded = %+v", deg)
		}
		return nil
	})

	// Removing the opt-in label makes the Secret invisible to the operator.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var s corev1.Secret
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "ghcr-creds"}, &s); err != nil {
			return err
		}
		delete(s.Labels, SkillPullSecretLabel)
		return k8sClient.Update(ctx, &s)
	}); err != nil {
		t.Fatalf("unlabel ghcr-creds: %v", err)
	}

	eventually(t, "unlabeled Secret gates skill", func() error {
		var b v1alpha1.SkillBinding
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b-sql"}, &b); err != nil {
			return err
		}
		if len(b.Status.CatalogStatuses) != 1 ||
			b.Status.CatalogStatuses[0].State != StateMissingPullCredentials ||
			!strings.Contains(b.Status.CatalogStatuses[0].Message, "Secret ghcr-creds not found or not labeled") {
			return fmt.Errorf("b-sql status = %+v", b.Status)
		}
		return nil
	})
}
