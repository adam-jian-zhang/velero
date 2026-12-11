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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1api "k8s.io/api/batch/v1"
	corev1api "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/velero-io/velero/internal/ownerref"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	velerotest "github.com/velero-io/velero/pkg/test"
)

func TestOwnerRefJobRestoreEligibility(t *testing.T) {
	for _, baseline := range []bool{false, true} {
		source := "restore"
		if baseline {
			source = "baseline"
		}
		for _, mode := range []string{"created", "unselected", "excluded", "no backup references", "existing skip", "existing update", "completed"} {
			t.Run(source+"/"+mode, func(t *testing.T) {
				h := newHarness(t)
				resource := &velerotest.APIResource{Group: "batch", Version: "v1", Name: "jobs", Kind: "Job", Namespaced: true}
				backup := &batchv1api.Job{
					TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
					ObjectMeta: metav1.ObjectMeta{Name: "run", Namespace: "work", UID: "backup-job", OwnerReferences: []metav1.OwnerReference{
						{APIVersion: "batch/v1", Kind: "CronJob", Name: "schedule", UID: "backup-cronjob", Controller: ptr.To(true)},
					}},
					Spec: batchv1api.JobSpec{Template: corev1api.PodTemplateSpec{Spec: corev1api.PodSpec{
						RestartPolicy: corev1api.RestartPolicyNever,
						Containers:    []corev1api.Container{{Name: "task", Image: "test.invalid/task"}},
					}}},
				}
				if mode == "no backup references" {
					backup.OwnerReferences = nil
				}
				if mode == "completed" {
					backup.Status.CompletionTime = ptr.To(metav1.Now())
				}
				var liveReferences []metav1.OwnerReference
				if mode == "existing skip" || mode == "existing update" {
					live := backup.DeepCopy()
					live.UID = "existing-job"
					liveReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: "live-schedule", UID: "live-cronjob", Controller: ptr.To(true)}}
					live.OwnerReferences = liveReferences
					resource.Items = []metav1.Object{live}
				}
				h.AddItems(t, resource)
				creates := 0
				h.DynamicClient.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
					creates++
					obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
					assert.Empty(t, obj.GetOwnerReferences(), "ownership must be stripped before Create")
					obj.SetUID("created-job")
					err := h.DynamicClient.Tracker().Create(action.GetResource(), obj, action.GetNamespace())
					return true, obj, err
				})
				scope := ownerref.NewScope()
				if mode != "unselected" {
					require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- group: batch\n  kind: Job"}}, baseline))
				}
				if mode == "excluded" {
					require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"outOfScope": "- group: batch\n  kind: Job"}}, false))
				}
				state := ownerref.NewState(scope)
				r := defaultRestore().IncludedResources("jobs.batch").Result()
				if mode == "existing update" {
					r.Spec.ExistingResourcePolicy = velerov1.ResourcePolicyTypeUpdate
				}
				_, errs := h.restorer.Restore(&Request{
					Restore: r, Backup: defaultBackup().Result(), Log: h.log, OwnerRefRelink: state,
					BackupReader: velerotest.NewTarWriter(t).AddItems("jobs.batch", backup).Done(),
				}, nil, nil)
				require.True(t, errs.IsEmpty(), "%+v", errs)
				records, queue := state.Complete()
				if mode == "created" {
					require.Len(t, queue, 1)
					assert.Equal(t, types.UID("created-job"), queue[0].RestoredUID)
					assert.Equal(t, backup.OwnerReferences, queue[0].OriginalOwnerReferences)
				} else {
					assert.Empty(t, queue)
				}
				live, err := h.DynamicClient.Resource(resource.GVR()).Namespace("work").Get(t.Context(), backup.Name, metav1.GetOptions{})
				if mode == "completed" {
					assert.True(t, apierrors.IsNotFound(err), "%v", err)
					assert.Zero(t, creates)
					assert.NotContains(t, records, backup.UID)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, liveReferences, live.GetOwnerReferences(), "ownership must remain unchanged until relinking")
				if mode == "existing skip" || mode == "existing update" {
					assert.Zero(t, creates)
				} else {
					assert.Equal(t, 1, creates)
					assert.Equal(t, types.UID("created-job"), records[backup.UID].LiveUID)
				}
			})
		}
	}
}

func TestOwnerRefJobAndPVCResolveParentsRegisteredLater(t *testing.T) {
	for _, parentGVK := range []schema.GroupVersionKind{
		batchv1api.SchemeGroupVersion.WithKind("CronJob"),
		{Group: "example.io", Version: "v1", Kind: "Parent"},
	} {
		t.Run(parentGVK.Kind, func(t *testing.T) {
			h := newHarness(t)
			h.AddItems(t, &velerotest.APIResource{Group: "batch", Version: "v1", Name: "jobs", Kind: "Job", Namespaced: true})
			h.AddItems(t, velerotest.PVCs())
			h.AddItems(t, &velerotest.APIResource{Group: parentGVK.Group, Version: parentGVK.Version, Name: "parents", Kind: parentGVK.Kind, Namespaced: true})
			scope := ownerref.NewScope()
			require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- group: batch\n  kind: Job\n- kind: PersistentVolumeClaim"}}, true))
			state := ownerref.NewState(scope)
			ctx := &restoreContext{ownerRefRelink: state, discoveryHelper: h.discoveryHelper}
			parent := &unstructured.Unstructured{}
			parent.SetGroupVersionKind(parentGVK)
			parent.SetName("parent")
			parent.SetNamespace("work")
			parent.SetUID("backup-parent")
			job := &unstructured.Unstructured{}
			job.SetGroupVersionKind(batchv1api.SchemeGroupVersion.WithKind("Job"))
			job.SetName("run")
			job.SetNamespace("work")
			job.SetUID("backup-job")
			job.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: parentGVK.GroupVersion().String(), Kind: parentGVK.Kind, Name: parent.GetName(), UID: parent.GetUID(), Controller: ptr.To(true)}})
			pvc := &unstructured.Unstructured{}
			pvc.SetGroupVersionKind(corev1api.SchemeGroupVersion.WithKind("PersistentVolumeClaim"))
			pvc.SetName("disk")
			pvc.SetNamespace("work")
			pvc.SetUID("backup-pvc")
			pvc.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.GetName(), UID: job.GetUID(), Controller: ptr.To(true)}})
			base := velerotest.NewFakeControllerRuntimeClient(t)
			// Register each parent after its dependent to exercise the completed map.
			for _, backup := range []*unstructured.Unstructured{pvc, job, parent} {
				live := backup.DeepCopy()
				live.SetUID(types.UID("live-" + backup.GetName()))
				live.SetOwnerReferences(nil)
				require.NoError(t, base.Create(t.Context(), live))
				ctx.registerOwnerRefObject(backup, live, live.GroupVersionKind(), true)
			}
			assert.False(t, scope.IsInScope(parentGVK), "the root owner need not be selected as a child")
			r := newOwnerRefRestore()
			warnings, errs := ApplyOwnerRefRelinking(t.Context(), base, r, state)
			assert.True(t, warnings.IsEmpty(), "%+v", warnings)
			require.True(t, errs.IsEmpty(), "%+v", errs)
			assert.Equal(t, 2, r.Status.OwnerRefsRelinked, "patch each selected child once")
			for _, backup := range []*unstructured.Unstructured{job, pvc} {
				live := &unstructured.Unstructured{}
				live.SetGroupVersionKind(backup.GroupVersionKind())
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(backup), live))
				want := *backup.GetOwnerReferences()[0].DeepCopy()
				want.UID = types.UID("live-" + want.Name)
				assert.Equal(t, []metav1.OwnerReference{want}, live.GetOwnerReferences())
			}
		})
	}
}
