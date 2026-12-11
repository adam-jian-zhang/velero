//go:build integration

/*
Copyright The Velero Contributors.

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

package restore

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1api "k8s.io/api/batch/v1"
	corev1api "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/velero-io/velero/internal/ownerref"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
)

func TestOwnerRefAPISchemaAndOptimisticOwnerRefPatches(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "v1", "bases")}, ErrorIfCRDPathMissing: true}
	config, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, batchv1api.AddToScheme(scheme))
	require.NoError(t, corev1api.AddToScheme(scheme))
	require.NoError(t, velerov1.AddToScheme(scheme))
	c, err := client.New(config, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := context.Background()
	ns := &corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ownerref-test"}}
	require.NoError(t, c.Create(ctx, ns))
	parent := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: ns.Name}}
	child := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "child", Namespace: ns.Name}}
	require.NoError(t, c.Create(ctx, parent))
	require.NoError(t, c.Create(ctx, child))
	stale := child.DeepCopy()
	child.Annotations = map[string]string{"concurrent": "update"}
	require.NoError(t, c.Update(ctx, child))
	updated := stale.DeepCopy()
	updated.Annotations = map[string]string{"other": "update"}
	assert.True(t, apierrors.IsConflict(c.Patch(ctx, updated, client.MergeFromWithOptions(stale, client.MergeFromWithOptimisticLock{}))))
	r := &velerov1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "restore", Namespace: ns.Name}, Spec: velerov1.RestoreSpec{BackupName: "backup", OwnerRefConfigMap: &corev1api.TypedLocalObjectReference{Kind: "ConfigMap", Name: "scope"}}}
	state := ownerref.NewState(ownerref.NewScope())
	state.Register("backup-parent", ownerref.UIDMappingRecord{
		LiveUID: parent.UID, GroupKind: schema.GroupKind{Kind: "ConfigMap"}, APIVersion: "v1",
		Name: parent.Name, Namespace: parent.Namespace,
	})
	state.Enqueue(ownerref.OwnerPatchRequest{
		Version: "v1", Kind: "ConfigMap", Name: child.Name, Namespace: child.Namespace,
		RestoredUID:             child.UID,
		OriginalOwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: parent.Name, UID: "backup-parent"}},
	})
	require.NoError(t, c.Create(ctx, r))
	warnings, errs := ApplyOwnerRefRelinking(ctx, c, r, state)
	assert.True(t, warnings.IsEmpty(), "%+v", warnings)
	require.True(t, errs.IsEmpty(), "%+v", errs)
	assert.Equal(t, 1, r.Status.OwnerRefsRelinked)
	require.NoError(t, c.Update(ctx, r))
	loaded := &velerov1.Restore{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(r), loaded))
	assert.Equal(t, r.Spec.OwnerRefConfigMap, loaded.Spec.OwnerRefConfigMap)
	assert.Equal(t, 1, loaded.Status.OwnerRefsRelinked)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(child), child))
	require.Len(t, child.OwnerReferences, 1)
	assert.Equal(t, parent.UID, child.OwnerReferences[0].UID)
	assert.Equal(t, "update", child.Annotations["concurrent"])
	snapshots := &corev1api.ConfigMapList{}
	require.NoError(t, c.List(ctx, snapshots, client.InNamespace(ns.Name)))
	assert.Len(t, snapshots.Items, 2, "single-stage relinking must not create snapshot ConfigMaps")

	// Namespace children use the same optimistic merge path, preserving a live
	// owner and retrying from a fresh GET after a concurrent Namespace update.
	root := &corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ownerref-root"}}
	liveOwner := &corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ownerref-live-owner"}}
	require.NoError(t, c.Create(ctx, root))
	require.NoError(t, c.Create(ctx, liveOwner))
	ns.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: liveOwner.Name, UID: liveOwner.UID}}
	require.NoError(t, c.Update(ctx, ns))
	originalLiveRef := ns.OwnerReferences[0]
	namespaceState := ownerref.NewState(ownerref.NewScope())
	namespaceState.Enqueue(ownerref.OwnerPatchRequest{
		Version: "v1", Kind: "Namespace", Name: ns.Name, RestoredUID: ns.UID,
		OriginalOwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: root.Name, UID: "backup-root"}},
	})
	namespaceState.Register("backup-root", ownerref.UIDMappingRecord{LiveUID: root.UID, GroupKind: schema.GroupKind{Kind: "Namespace"}, APIVersion: "v1", Name: root.Name})
	namespacePatches := 0
	intercept := &ownerRefInterceptClient{Client: c, patch: func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		namespacePatches++
		if namespacePatches == 1 {
			concurrent := &corev1api.Namespace{}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Name: ns.Name}, concurrent))
			concurrent.Annotations = map[string]string{"concurrent": "preserved"}
			require.NoError(t, c.Update(ctx, concurrent))
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}
	warnings, errs = ApplyOwnerRefRelinking(ctx, intercept, r, namespaceState)
	require.True(t, warnings.IsEmpty(), "%+v", warnings)
	require.True(t, errs.IsEmpty(), "%+v", errs)
	assert.Equal(t, 2, namespacePatches)
	assert.Equal(t, 2, r.Status.OwnerRefsRelinked)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: ns.Name}, ns))
	require.Len(t, ns.OwnerReferences, 2)
	assert.Equal(t, originalLiveRef, ns.OwnerReferences[0])
	assert.Equal(t, root.UID, ns.OwnerReferences[1].UID)
	assert.Equal(t, "preserved", ns.Annotations["concurrent"])
	require.NoError(t, c.Update(ctx, r))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(r), loaded))
	assert.Equal(t, 2, loaded.Status.OwnerRefsRelinked)

	// envtest has no CronJob or Job controller; this verifies metadata relinking,
	// not scheduling, execution continuity, or history cleanup.
	t.Run("CronJob-owned Job", func(t *testing.T) {
		jobSpec := batchv1api.JobSpec{Template: corev1api.PodTemplateSpec{Spec: corev1api.PodSpec{
			RestartPolicy: corev1api.RestartPolicyNever,
			Containers:    []corev1api.Container{{Name: "task", Image: "test.invalid/task"}},
		}}}
		cronJob := &batchv1api.CronJob{
			ObjectMeta: metav1.ObjectMeta{Name: "schedule", Namespace: ns.Name},
			Spec: batchv1api.CronJobSpec{
				Schedule: "0 * * * *", JobTemplate: batchv1api.JobTemplateSpec{Spec: jobSpec},
			},
		}
		require.NoError(t, c.Create(ctx, cronJob))
		preservedRef := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: parent.Name, UID: parent.UID}
		job := &batchv1api.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "scheduled-run", Namespace: ns.Name, OwnerReferences: []metav1.OwnerReference{preservedRef}},
			Spec:       jobSpec,
		}
		require.NoError(t, c.Create(ctx, job))
		jobScope := ownerref.NewScope()
		require.NoError(t, jobScope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- group: batch\n  kind: Job"}}, true))
		assert.True(t, jobScope.IsInScope(batchv1api.SchemeGroupVersion.WithKind("Job")))
		assert.False(t, jobScope.IsInScope(batchv1api.SchemeGroupVersion.WithKind("CronJob")))
		jobState := ownerref.NewState(jobScope)
		jobState.Enqueue(ownerref.OwnerPatchRequest{
			Group: "batch", Version: "v1", Kind: "Job", Name: job.Name, Namespace: job.Namespace,
			RestoredUID:             job.UID,
			OriginalOwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: cronJob.Name, UID: "backup-cronjob", Controller: ptr.To(true)}},
		})
		jobState.Register("backup-cronjob", ownerref.UIDMappingRecord{
			LiveUID: cronJob.UID, GroupKind: schema.GroupKind{Group: "batch", Kind: "CronJob"}, APIVersion: "batch/v1",
			Name: cronJob.Name, Namespace: cronJob.Namespace,
		})
		patches, conflicts := 0, 0
		jobClient := &ownerRefInterceptClient{Client: c, patch: func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			if patches == 1 {
				concurrent := &batchv1api.Job{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(job), concurrent))
				concurrent.Annotations = map[string]string{"concurrent": "preserved"}
				require.NoError(t, c.Update(ctx, concurrent))
			}
			patchErr := c.Patch(ctx, obj, patch, opts...)
			if apierrors.IsConflict(patchErr) {
				conflicts++
			}
			return patchErr
		}}
		before := r.Status.OwnerRefsRelinked
		warnings, errs := ApplyOwnerRefRelinking(ctx, jobClient, r, jobState)
		require.True(t, warnings.IsEmpty(), "%+v", warnings)
		require.True(t, errs.IsEmpty(), "%+v", errs)
		assert.Equal(t, 2, patches)
		assert.Equal(t, 1, conflicts)
		assert.Equal(t, before+1, r.Status.OwnerRefsRelinked)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(job), job))
		require.Len(t, job.OwnerReferences, 2)
		assert.Equal(t, preservedRef, job.OwnerReferences[0])
		assert.Equal(t, cronJob.UID, job.OwnerReferences[1].UID)
		assert.Equal(t, ptr.To(true), job.OwnerReferences[1].Controller)
		assert.Equal(t, "preserved", job.Annotations["concurrent"])
		require.NoError(t, c.Update(ctx, r))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(r), loaded))
		assert.Equal(t, before+1, loaded.Status.OwnerRefsRelinked)
	})

	// This API-only case verifies PVC metadata relinking, not volume controller
	// lifecycle behavior: envtest does not run those Kubernetes controllers.
	t.Run("Pod-owned PVC", func(t *testing.T) {
		pod := &corev1api.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-parent", Namespace: ns.Name},
			Spec:       corev1api.PodSpec{Containers: []corev1api.Container{{Name: "app", Image: "test.invalid/app"}}},
		}
		require.NoError(t, c.Create(ctx, pod))
		preservedRef := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: parent.Name, UID: parent.UID}
		pvc := &corev1api.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "disk", Namespace: ns.Name, OwnerReferences: []metav1.OwnerReference{preservedRef}},
			Spec: corev1api.PersistentVolumeClaimSpec{
				AccessModes:      []corev1api.PersistentVolumeAccessMode{corev1api.ReadWriteOnce},
				Resources:        corev1api.VolumeResourceRequirements{Requests: corev1api.ResourceList{corev1api.ResourceStorage: resource.MustParse("1Gi")}},
				StorageClassName: ptr.To(""),
			},
		}
		require.NoError(t, c.Create(ctx, pvc))
		pvcScope := ownerref.NewScope()
		require.NoError(t, pvcScope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- group: ''\n  kind: PersistentVolumeClaim"}}, true))
		assert.True(t, pvcScope.IsInScope(corev1api.SchemeGroupVersion.WithKind("PersistentVolumeClaim")))
		assert.False(t, pvcScope.IsInScope(corev1api.SchemeGroupVersion.WithKind("Pod")))
		pvcState := ownerref.NewState(pvcScope)
		pvcState.Enqueue(ownerref.OwnerPatchRequest{
			Version: "v1", Kind: "PersistentVolumeClaim", Name: pvc.Name, Namespace: pvc.Namespace,
			RestoredUID:             pvc.UID,
			OriginalOwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: "backup-pod", Controller: ptr.To(true)}},
		})
		pvcState.Register("backup-pod", ownerref.UIDMappingRecord{
			LiveUID: pod.UID, GroupKind: schema.GroupKind{Kind: "Pod"}, APIVersion: "v1",
			Name: pod.Name, Namespace: pod.Namespace,
		})
		patches, conflicts := 0, 0
		pvcClient := &ownerRefInterceptClient{Client: c, patch: func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			if patches == 1 {
				concurrent := &corev1api.PersistentVolumeClaim{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), concurrent))
				concurrent.Annotations = map[string]string{"concurrent": "preserved"}
				require.NoError(t, c.Update(ctx, concurrent))
			}
			patchErr := c.Patch(ctx, obj, patch, opts...)
			if apierrors.IsConflict(patchErr) {
				conflicts++
			}
			return patchErr
		}}
		before := r.Status.OwnerRefsRelinked
		warnings, errs := ApplyOwnerRefRelinking(ctx, pvcClient, r, pvcState)
		require.True(t, warnings.IsEmpty(), "%+v", warnings)
		require.True(t, errs.IsEmpty(), "%+v", errs)
		assert.Equal(t, 2, patches)
		assert.Equal(t, 1, conflicts)
		assert.Equal(t, before+1, r.Status.OwnerRefsRelinked)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), pvc))
		require.Len(t, pvc.OwnerReferences, 2)
		assert.Equal(t, preservedRef, pvc.OwnerReferences[0])
		assert.Equal(t, pod.UID, pvc.OwnerReferences[1].UID)
		assert.Equal(t, ptr.To(true), pvc.OwnerReferences[1].Controller)
		assert.Equal(t, "preserved", pvc.Annotations["concurrent"])
		require.NoError(t, c.Update(ctx, r))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(r), loaded))
		assert.Equal(t, before+1, loaded.Status.OwnerRefsRelinked)
	})

	t.Run("namespace validation from observed metadata", func(t *testing.T) {
		typed, err := kubernetes.NewForConfig(config)
		require.NoError(t, err)
		// The typed client supplies the request namespace; the submitted object omits it.
		parentInput := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "scope-parent"}}
		parent, err := typed.CoreV1().ConfigMaps(ns.Name).Create(ctx, parentInput, metav1.CreateOptions{})
		require.NoError(t, err)
		assert.Empty(t, parentInput.Namespace)
		assert.Equal(t, ns.Name, parent.Namespace)
		otherNS := &corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ownerref-scope-other"}}
		require.NoError(t, c.Create(ctx, otherNS))
		for _, tc := range []struct {
			name, childNamespace     string
			clusterParent, wantPatch bool
		}{
			{name: "same-ns", childNamespace: ns.Name, wantPatch: true},
			{name: "cross-ns", childNamespace: otherNS.Name},
			{name: "cluster-to-ns", childNamespace: ns.Name, clusterParent: true, wantPatch: true},
			{name: "cluster-to-cluster", clusterParent: true, wantPatch: true},
			{name: "ns-to-cluster"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				preserved := metav1.OwnerReference{APIVersion: "v1", Kind: "Namespace", Name: liveOwner.Name, UID: liveOwner.UID}
				metadata := metav1.ObjectMeta{Name: "ownerref-scope-" + tc.name, OwnerReferences: []metav1.OwnerReference{preserved}}
				var child, owner client.Object
				childKind, ownerKind := "ConfigMap", "ConfigMap"
				if tc.childNamespace == "" {
					childKind = "Namespace"
					child = &corev1api.Namespace{ObjectMeta: metadata}
					require.NoError(t, c.Create(ctx, child))
				} else {
					child, err = typed.CoreV1().ConfigMaps(tc.childNamespace).Create(ctx, &corev1api.ConfigMap{ObjectMeta: metadata}, metav1.CreateOptions{})
					require.NoError(t, err)
				}
				assert.Equal(t, tc.childNamespace, child.GetNamespace())
				owner = parent
				if tc.clusterParent {
					owner, ownerKind = root, "Namespace"
				}
				toUnstructured := func(obj client.Object, kind string) *unstructured.Unstructured {
					content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
					require.NoError(t, err)
					u := &unstructured.Unstructured{Object: content}
					u.SetGroupVersionKind(corev1api.SchemeGroupVersion.WithKind(kind))
					return u
				}
				childLive, parentLive := toUnstructured(child, childKind), toUnstructured(owner, ownerKind)
				childBackup, parentBackup := childLive.DeepCopy(), parentLive.DeepCopy()
				childBackup.SetUID("backup-child")
				parentBackup.SetUID("backup-parent")
				if tc.childNamespace != "" {
					childBackup.SetNamespace("backup-source")
				}
				if !tc.clusterParent {
					parentBackup.SetNamespace("backup-source")
				}
				ref := metav1.OwnerReference{APIVersion: "v1", Kind: ownerKind, Name: owner.GetName(), UID: parentBackup.GetUID()}
				childBackup.SetOwnerReferences([]metav1.OwnerReference{ref})
				scope := ownerref.NewScope()
				require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- kind: ConfigMap\n- kind: Namespace"}}, false))
				state := ownerref.NewState(scope)
				registration := &restoreContext{ownerRefRelink: state, kbClient: c}
				// No scope discovery helper is supplied. Resolve only after the parent is registered.
				registration.registerOwnerRefObject(childBackup, childLive, childLive.GroupVersionKind(), true)
				registration.registerOwnerRefObject(parentBackup, parentLive, parentLive.GroupVersionKind(), false)
				patches := 0
				api := &ownerRefInterceptClient{Client: c, patch: func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					return c.Patch(ctx, obj, patch, opts...)
				}}
				before := r.Status.OwnerRefsRelinked
				warnings, errs := ApplyOwnerRefRelinking(ctx, api, r, state)
				require.True(t, errs.IsEmpty(), "%+v", errs)
				wantRefs := []metav1.OwnerReference{preserved}
				if tc.wantPatch {
					assert.True(t, warnings.IsEmpty(), "%+v", warnings)
					assert.Equal(t, 1, patches)
					assert.Equal(t, before+1, r.Status.OwnerRefsRelinked)
					ref.UID = owner.GetUID()
					wantRefs = append(wantRefs, ref)
				} else {
					assert.False(t, warnings.IsEmpty())
					assert.Zero(t, patches)
					assert.Equal(t, before, r.Status.OwnerRefsRelinked)
				}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(child), child))
				assert.Equal(t, wantRefs, child.GetOwnerReferences())
				require.NoError(t, c.Update(ctx, r))
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(r), loaded))
				assert.Equal(t, r.Status.OwnerRefsRelinked, loaded.Status.OwnerRefsRelinked)
			})
		}
	})

}
