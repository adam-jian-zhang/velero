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
	corev1api "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"

	"github.com/velero-io/velero/internal/ownerref"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	velerotest "github.com/velero-io/velero/pkg/test"
	"github.com/velero-io/velero/pkg/util/results"
)

func TestOwnerRefPVCRestoreEligibility(t *testing.T) {
	for _, baseline := range []bool{false, true} {
		source := "restore"
		if baseline {
			source = "baseline"
		}
		for _, mode := range []string{"created", "unselected", "excluded", "no backup references", "existing skip", "existing update"} {
			t.Run(source+"/"+mode, func(t *testing.T) {
				h := newHarness(t)
				h.AddItems(t, velerotest.PVCs())
				gvr := schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
				backup := &corev1api.PersistentVolumeClaim{
					TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
					ObjectMeta: metav1.ObjectMeta{Name: "disk", Namespace: "work", UID: "backup-pvc", OwnerReferences: []metav1.OwnerReference{
						{APIVersion: "v1", Kind: "Pod", Name: "parent", UID: "backup-pod"},
					}},
				}
				if mode == "no backup references" {
					backup.OwnerReferences = nil
				}
				var liveReferences []metav1.OwnerReference
				if mode == "existing skip" || mode == "existing update" {
					live := backup.DeepCopy()
					live.UID = "existing-pvc"
					liveReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "live-parent", UID: "live-pod"}}
					live.OwnerReferences = liveReferences
					h.AddItems(t, velerotest.PVCs(live))
				}
				creates := 0
				h.DynamicClient.PrependReactor("create", "persistentvolumeclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
					creates++
					obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
					assert.Empty(t, obj.GetOwnerReferences(), "ownership must be stripped before Create")
					obj.SetUID("created-pvc")
					err := h.DynamicClient.Tracker().Create(action.GetResource(), obj, action.GetNamespace())
					return true, obj, err
				})
				scope := ownerref.NewScope()
				if mode != "unselected" {
					require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- group: ''\n  kind: PersistentVolumeClaim"}}, baseline))
				}
				if mode == "excluded" {
					require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"outOfScope": "- kind: PersistentVolumeClaim"}}, false))
				}
				state := ownerref.NewState(scope)
				r := defaultRestore().IncludedResources("persistentvolumeclaims").Result()
				if mode == "existing update" {
					r.Spec.ExistingResourcePolicy = velerov1.ResourcePolicyTypeUpdate
				}
				_, errs := h.restorer.Restore(&Request{
					Restore: r, Backup: defaultBackup().Result(), Log: h.log, OwnerRefRelink: state,
					BackupReader: velerotest.NewTarWriter(t).AddItems("persistentvolumeclaims", backup).Done(),
				}, nil, nil)
				require.True(t, errs.IsEmpty(), "%+v", errs)
				records, queue := state.Complete()
				if mode == "created" {
					require.Len(t, queue, 1)
					assert.Equal(t, types.UID("created-pvc"), queue[0].RestoredUID)
					assert.Equal(t, backup.OwnerReferences, queue[0].OwnerReferences)
				} else {
					assert.Empty(t, queue)
				}
				live, err := h.DynamicClient.Resource(gvr).Namespace("work").Get(t.Context(), "disk", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, liveReferences, live.GetOwnerReferences(), "ownership must remain unchanged until relinking")
				if mode == "existing skip" || mode == "existing update" {
					assert.Zero(t, creates)
				} else {
					assert.Equal(t, 1, creates)
					assert.Equal(t, types.UID("created-pvc"), records[backup.UID].LiveUID)
				}
			})
		}
	}
}

func TestOwnerRefPVCParentResolutionIndependentOfChildDenyList(t *testing.T) {
	for _, parent := range []schema.GroupVersionKind{
		{Version: "v1", Kind: "Pod"},
		{Version: "v1", Kind: "ReplicationController"},
		{Group: "apps", Version: "v1", Kind: "ReplicaSet"},
		{Group: "batch", Version: "v1", Kind: "Job"},
		{Group: "apps", Version: "v1", Kind: "StatefulSet"},
		{Group: "example.io", Version: "v1", Kind: "DataVolume"},
	} {
		t.Run(parent.Kind, func(t *testing.T) {
			h := newHarness(t)
			h.AddItems(t, velerotest.PVCs())
			h.AddItems(t, &velerotest.APIResource{Group: parent.Group, Version: parent.Version, Name: "parents", Kind: parent.Kind, Namespaced: true})
			scope := ownerref.NewScope()
			require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- kind: PersistentVolumeClaim"}}, true))
			state := ownerref.NewState(scope)
			ctx := &restoreContext{ownerRefRelink: state, discoveryHelper: h.discoveryHelper}
			child := &unstructured.Unstructured{}
			child.SetGroupVersionKind(corev1api.SchemeGroupVersion.WithKind("PersistentVolumeClaim"))
			child.SetName("disk")
			child.SetNamespace("work")
			child.SetUID("backup-pvc")
			child.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: parent.GroupVersion().String(), Kind: parent.Kind, Name: "parent", UID: "backup-parent"}})
			liveChild := child.DeepCopy()
			liveChild.SetUID("live-pvc")
			liveChild.SetOwnerReferences(nil)
			ctx.registerOwnerRefObject(child, liveChild, liveChild.GroupVersionKind(), true)
			backupParent := &unstructured.Unstructured{}
			backupParent.SetGroupVersionKind(parent)
			backupParent.SetName("parent")
			backupParent.SetNamespace("work")
			backupParent.SetUID("backup-parent")
			backupParent.SetOwnerReferences([]metav1.OwnerReference{newOwnerRef("root", "root")})
			liveParent := backupParent.DeepCopy()
			liveParent.SetUID("live-parent")
			liveParent.SetOwnerReferences(nil)
			// Register the parent after its dependent, regardless of child selection or denial.
			ctx.registerOwnerRefObject(backupParent, liveParent, parent, true)
			records, queue := state.Complete()
			require.Len(t, queue, 1, "parent child-denial/selection must not prevent parent registration")
			assert.False(t, scope.IsInScope(parent))
			assert.Equal(t, types.UID("live-parent"), records["backup-parent"].LiveUID)
			for _, mode := range []string{"valid", "missing", "renamed", "wrong kind", "wrong namespace", "unknown scope", "unknown version"} {
				t.Run(mode, func(t *testing.T) {
					record := records["backup-parent"]
					switch mode {
					case "renamed":
						record.Name = "other"
					case "wrong kind":
						record.GroupKind.Kind = "Other"
					case "wrong namespace":
						record.Namespace = "other"
					case "unknown scope":
						record.Scope = ownerref.ScopeUnknown
					case "unknown version":
						record.APIVersion = ""
					}
					parents := map[types.UID]ownerref.UIDMappingRecord{"backup-parent": record}
					if mode == "missing" {
						delete(parents, "backup-parent")
					}
					warnings := results.Result{}
					resolved := resolveOwnerReferences(queue[0], parents, &warnings)
					if mode == "valid" {
						require.Len(t, resolved, 1)
						assert.Equal(t, types.UID("live-parent"), resolved[0].UID)
						assert.True(t, warnings.IsEmpty(), "%+v", warnings)
					} else {
						assert.Empty(t, resolved)
						assert.False(t, warnings.IsEmpty())
					}
				})
			}
		})
	}
}
