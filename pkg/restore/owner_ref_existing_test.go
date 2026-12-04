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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestOwnerRefExistingParentSkipRegistration(t *testing.T) {
	for _, disableCache := range []bool{false, true} {
		for _, tc := range []struct {
			name                             string
			policy                           velerov1.ResourcePolicyType
			selected, excluded, failedLookup bool
			missingBackupUID, missingLiveUID bool
			remap                            bool
		}{
			{name: "default skip"},
			{name: "remapped skip", remap: true},
			{name: "none skip", policy: velerov1.ResourcePolicyTypeNone},
			{name: "update", policy: velerov1.ResourcePolicyTypeUpdate},
			{name: "selected existing parent", policy: velerov1.ResourcePolicyTypeNone, selected: true},
			{name: "excluded before lookup", excluded: true},
			{name: "failed lookup", failedLookup: true},
			{name: "missing backup UID", missingBackupUID: true},
			{name: "missing live UID", missingLiveUID: true},
		} {
			// The informer cases exercise cached observations; direct GET failure
			// is covered with the informer disabled.
			if tc.failedLookup && !disableCache {
				continue
			}
			t.Run(fmt.Sprintf("%s/disable-cache=%t", tc.name, disableCache), func(t *testing.T) {
				targetNamespace := "work"
				if tc.remap {
					targetNamespace = "destination"
				}
				h := newHarness(t)
				h.AddItems(t, velerotest.Secrets())
				h.restorer.resourcePriorities.HighPriorities = []string{"secrets", "mycustomkinds.mygroup.io"}
				parent := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"replicas": int64(3)}}}
				parent.SetGroupVersionKind(schema.GroupVersionKind{Group: "mygroup.io", Version: "v1", Kind: "MyCustomKind"})
				parent.SetName("parent")
				parent.SetNamespace("work")
				parent.SetUID("parent-old")
				parent.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Secret", Name: "root", UID: "backup-root", Controller: ptr.To(true)}})
				liveParent := parent.DeepCopy()
				liveParent.SetUID("parent-live")
				liveParent.SetNamespace(targetNamespace)
				liveParent.Object["spec"] = map[string]any{"replicas": int64(5)}
				liveParent.SetLabels(map[string]string{"live": "preserved"})
				liveParent.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Secret", Name: "live-root", UID: "live-root", Controller: ptr.To(true)}})
				if tc.missingBackupUID {
					parent.SetUID("")
				}
				if tc.missingLiveUID {
					liveParent.SetUID("")
				}
				resource := &velerotest.APIResource{Group: "mygroup.io", Version: "v1", Name: "mycustomkinds", Kind: "MyCustomKind", Namespaced: true, Items: []metav1.Object{liveParent}}
				h.AddItems(t, resource)
				before, err := h.DynamicClient.Resource(resource.GVR()).Namespace(targetNamespace).Get(t.Context(), parent.GetName(), metav1.GetOptions{})
				require.NoError(t, err)
				if tc.failedLookup {
					h.DynamicClient.PrependReactor("get", "mycustomkinds", func(ktesting.Action) (bool, runtime.Object, error) {
						return true, nil, apierrors.NewForbidden(resource.GVR().GroupResource(), parent.GetName(), fmt.Errorf("parent lookup denied"))
					})
				}
				var request *Request
				h.DynamicClient.PrependReactor("create", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
					assert.NotContains(t, request.RestoredItems, itemKey{resource: resourceKey(parent), namespace: targetNamespace, name: "parent"}, "the child is restored before the parent is processed")
					obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
					assert.Empty(t, obj.GetOwnerReferences())
					obj.SetUID("child-live")
					return true, obj, h.DynamicClient.Tracker().Create(action.GetResource(), obj, action.GetNamespace())
				})
				child := &corev1api.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{
					Name: "child", Namespace: "work", UID: "child-old", OwnerReferences: []metav1.OwnerReference{{APIVersion: "mygroup.io/v1", Kind: "MyCustomKind", Name: parent.GetName(), UID: "parent-old", Controller: ptr.To(true)}},
				}}
				scope := ownerref.NewScope()
				inclusions := "- kind: Secret"
				if tc.selected {
					inclusions += "\n- group: mygroup.io\n  kind: MyCustomKind"
				}
				require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": inclusions}}, false))
				state := ownerref.NewState(scope)
				r := defaultRestore().IncludedResources("secrets", "mycustomkinds.mygroup.io").Result()
				r.Spec.ExistingResourcePolicy = tc.policy
				if tc.remap {
					r.Spec.NamespaceMapping = map[string]string{"work": targetNamespace}
				}
				if tc.excluded {
					r.Spec.ExcludedResources = []string{"mycustomkinds.mygroup.io"}
				}
				request = &Request{
					Restore: r, Backup: defaultBackup().Result(), Log: h.log, OwnerRefRelink: state,
					DisableInformerCache: disableCache,
					BackupReader:         velerotest.NewTarWriter(t).AddItems("secrets", child).AddItems("mycustomkinds.mygroup.io", parent).Done(),
				}
				warnings, errs := h.restorer.Restore(request, nil, nil)
				require.True(t, errs.IsEmpty(), "%+v", errs)
				if tc.excluded {
					assert.True(t, warnings.IsEmpty(), "%+v", warnings)
				} else if tc.failedLookup {
					assert.Contains(t, fmt.Sprint(warnings), "parent lookup denied")
				} else if tc.policy == velerov1.ResourcePolicyTypeUpdate {
					assert.True(t, warnings.IsEmpty(), "%+v", warnings)
					assert.Equal(t, ItemRestoreResultUpdated, request.RestoredItems[itemKey{resource: resourceKey(parent), namespace: targetNamespace, name: "parent"}].action)
				} else {
					assert.Contains(t, fmt.Sprint(warnings), "in-cluster version is different than the backed-up version")
					assert.Equal(t, ItemRestoreResultSkipped, request.RestoredItems[itemKey{resource: resourceKey(parent), namespace: targetNamespace, name: "parent"}].action)
				}
				records, queue := state.Complete()
				require.Len(t, queue, 1, "only the newly created child queues, even if the parent is selected")
				assert.Equal(t, "child", queue[0].Name)
				assert.Equal(t, targetNamespace, queue[0].Namespace)
				wantRegistered := !tc.excluded && !tc.failedLookup && !tc.missingBackupUID && !tc.missingLiveUID
				if wantRegistered {
					require.Contains(t, records, types.UID("parent-old"))
					assert.Equal(t, types.UID("parent-live"), records["parent-old"].LiveUID)
					assert.Equal(t, targetNamespace, records["parent-old"].Namespace)
				} else {
					assert.NotContains(t, records, types.UID("parent-old"))
				}
				after, err := h.DynamicClient.Tracker().Get(resource.GVR(), targetNamespace, parent.GetName())
				require.NoError(t, err)
				if tc.policy == velerov1.ResourcePolicyTypeUpdate {
					updated := after.(*unstructured.Unstructured)
					assert.Equal(t, before.GetUID(), updated.GetUID())
					assert.Equal(t, targetNamespace, updated.GetNamespace())
					assert.Equal(t, parent.Object["spec"], updated.Object["spec"])
				} else {
					assert.Equal(t, before, after, "skipped parent content, UID, labels, and ownership remain unchanged")
				}
				liveChild, err := h.DynamicClient.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).Namespace(targetNamespace).Get(t.Context(), child.Name, metav1.GetOptions{})
				require.NoError(t, err)
				assert.Empty(t, liveChild.GetOwnerReferences(), "ownership remains stripped until relinking")
				base := velerotest.NewFakeControllerRuntimeClient(t, liveChild, before.DeepCopy())
				stageState := ownerref.NewState(scope)
				for uid, record := range records {
					stageState.Register(uid, record)
				}
				stageState.Enqueue(queue[0])
				patches := 0
				api := &ownerRefInterceptClient{Client: base, patch: func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					assert.Equal(t, "child", obj.GetName(), "relinking never patches the existing parent")
					return base.Patch(ctx, obj, patch, opts...)
				}}
				warnings, errs = ApplyOwnerRefRelinking(t.Context(), api, r, stageState)
				require.True(t, errs.IsEmpty(), "%+v", errs)
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(liveChild), liveChild))
				if wantRegistered {
					assert.True(t, warnings.IsEmpty(), "%+v", warnings)
					assert.Equal(t, 1, patches)
					assert.Equal(t, 1, r.Status.OwnerRefsRelinked)
					require.Len(t, liveChild.GetOwnerReferences(), 1)
					assert.Equal(t, types.UID("parent-live"), liveChild.GetOwnerReferences()[0].UID)
				} else {
					assert.Contains(t, fmt.Sprint(warnings), "parent missing")
					assert.Zero(t, patches)
					assert.Zero(t, r.Status.OwnerRefsRelinked)
					assert.Empty(t, liveChild.GetOwnerReferences())
				}
			})
		}
	}
}
