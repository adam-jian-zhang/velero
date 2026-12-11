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
	"path/filepath"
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
	"github.com/velero-io/velero/pkg/plugin/velero"
	riav2 "github.com/velero-io/velero/pkg/plugin/velero/restoreitemaction/v2"
	velerotest "github.com/velero-io/velero/pkg/test"
	"github.com/velero-io/velero/pkg/util/filesystem"
	"github.com/velero-io/velero/pkg/util/results"
)

func namespaceOwnerRefState(t *testing.T, child *corev1api.Namespace, refs ...metav1.OwnerReference) *ownerref.OwnerRefRelinkState {
	t.Helper()
	scope := ownerref.NewScope()
	require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- kind: Namespace"}}, false))
	state := ownerref.NewState(scope)
	if len(refs) == 0 {
		refs = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: "root", UID: "root-old"}}
	}
	// The owner is registered after the child was queued.
	state.Enqueue(ownerref.OwnerPatchRequest{
		Version: "v1", Kind: "Namespace", Name: child.Name, RestoredUID: child.UID,
		OriginalOwnerReferences: refs,
	})
	state.Register("root-old", ownerref.UIDMappingRecord{LiveUID: "root-new", GroupKind: schema.GroupKind{Kind: "Namespace"}, APIVersion: "v1", Name: "root"})
	return state
}

func TestOwnerRefNamespacePatchAndIdentity(t *testing.T) {
	for _, mode := range []string{"success", "replacement", "replacement after conflict", "missing UID", "forbidden", "adopted", "adopted with other owner", "replacement adopted"} {
		t.Run(mode, func(t *testing.T) {
			child := &corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work", UID: "created-work", OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: "live-owner", UID: "live-owner-uid"}}}}
			adopted := mode == "adopted" || mode == "adopted with other owner" || mode == "replacement adopted"
			incoming := []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: "root", UID: "root-old"}}
			if adopted {
				child.OwnerReferences[0].Controller = ptr.To(true)
				incoming[0].Controller = ptr.To(true)
			}
			if mode == "adopted with other owner" {
				incoming = append(incoming, metav1.OwnerReference{APIVersion: "v1", Kind: "Namespace", Name: "other-root", UID: "other-root-old"})
			}
			state := namespaceOwnerRefState(t, child, incoming...)
			state.Register("other-root-old", ownerref.UIDMappingRecord{LiveUID: "other-root-new", GroupKind: schema.GroupKind{Kind: "Namespace"}, APIVersion: "v1", Name: "other-root"})
			if mode == "replacement" || mode == "replacement adopted" {
				child.UID = "replacement"
			}
			if mode == "missing UID" {
				child.UID = ""
				state = namespaceOwnerRefState(t, child)
				child.UID = "created-work"
			}
			base := newOwnerRefRestoreClient(t, child)
			patches := 0
			c := &ownerRefInterceptClient{Client: base}
			c.patch = func(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind != "Namespace" {
					return base.Patch(ctx, obj, p, opts...)
				}
				patches++
				if mode == "forbidden" {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, obj.GetName(), fmt.Errorf("denied"))
				}
				if mode == "replacement after conflict" && patches == 1 {
					require.NoError(t, base.Delete(ctx, child))
					replacement := child.DeepCopy()
					replacement.UID = "replacement"
					replacement.ResourceVersion = ""
					replacement.Annotations = map[string]string{"concurrent": "preserved"}
					require.NoError(t, base.Create(ctx, replacement))
					return apierrors.NewConflict(schema.GroupResource{Resource: "namespaces"}, child.Name, fmt.Errorf("replaced"))
				}
				return base.Patch(ctx, obj, p, opts...)
			}
			// A failed Namespace must not prevent another child from being patched.
			other := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "work", UID: "other-uid"}}
			require.NoError(t, base.Create(t.Context(), other))
			state.Enqueue(ownerref.OwnerPatchRequest{Version: "v1", Kind: "ConfigMap", Name: other.Name, Namespace: other.Namespace, RestoredUID: other.UID, OriginalOwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: "root", UID: "root-old"}}})
			r := newOwnerRefRestore()
			warnings, errs := ApplyOwnerRefRelinking(t.Context(), c, r, state)
			assert.Equal(t, mode != "success" && mode != "forbidden", !warnings.IsEmpty(), "%+v", warnings)
			if mode == "replacement" || mode == "replacement after conflict" || mode == "replacement adopted" || mode == "missing UID" {
				require.NotEmpty(t, warnings.Cluster)
				expectedUID, observedUID := "created-work", "replacement"
				if mode == "missing UID" {
					expectedUID, observedUID = "", "created-work"
				}
				assert.Contains(t, warnings.Cluster[0], fmt.Sprintf("relinking replacement child: originally created UID %s, current UID %s", expectedUID, observedUID))
			}
			if adopted {
				require.NotEmpty(t, warnings.Cluster)
				assert.Contains(t, warnings.Cluster[len(warnings.Cluster)-1], "skipping incoming controlling ownerReference")
			}
			loaded := &corev1api.Namespace{}
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: child.Name}, loaded))
			if mode != "forbidden" {
				assert.True(t, errs.IsEmpty(), "%+v", errs)
				if adopted && mode != "adopted with other owner" {
					assert.Equal(t, 1, r.Status.OwnerRefsRelinked)
					assert.Zero(t, patches)
					assert.Equal(t, child.OwnerReferences, loaded.OwnerReferences)
				} else {
					assert.Equal(t, 2, r.Status.OwnerRefsRelinked)
					require.Len(t, loaded.OwnerReferences, 2)
					assert.Equal(t, child.OwnerReferences[0], loaded.OwnerReferences[0])
					if mode == "adopted with other owner" {
						assert.Equal(t, metav1.OwnerReference{APIVersion: "v1", Kind: "Namespace", Name: "other-root", UID: "other-root-new"}, loaded.OwnerReferences[1])
					} else {
						assert.Equal(t, metav1.OwnerReference{APIVersion: "v1", Kind: "Namespace", Name: "root", UID: "root-new"}, loaded.OwnerReferences[1])
					}
					if mode == "replacement after conflict" {
						assert.Equal(t, 2, patches)
						assert.Equal(t, "replacement", string(loaded.UID))
						assert.Equal(t, "preserved", loaded.Annotations["concurrent"])
					} else {
						assert.Equal(t, 1, patches)
					}
				}
			} else {
				assert.False(t, errs.IsEmpty())
				assert.Equal(t, 1, r.Status.OwnerRefsRelinked)
				assert.Equal(t, child.OwnerReferences, loaded.OwnerReferences, "failed Namespace ownership remains untouched")
				assert.Equal(t, 1, patches)
			}
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(other), other))
			require.Len(t, other.OwnerReferences, 1)
		})
	}
}

func TestOwnerRefNamespaceRejectsNamespacedOwner(t *testing.T) {
	child := &corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work", UID: "created-work"}}
	state := namespaceOwnerRefState(t, child)
	records, queue := state.Complete()
	record := records["root-old"]
	queue[0].OriginalOwnerReferences[0].Kind = "ConfigMap"
	record.GroupKind.Kind = "ConfigMap"
	record.Namespace = child.Name
	records["root-old"] = record
	warnings := results.Result{}
	assert.Empty(t, resolveOwnerReferences(queue[0], records, &warnings))
	assert.Contains(t, fmt.Sprint(warnings), "invalid owner scope")
}

func TestOwnerRefNamespaceManyToOneMappings(t *testing.T) {
	for _, active := range []bool{true, false} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("active=%t/existing=%t", active, existing), func(t *testing.T) {
				h := newHarness(t)
				h.AddItems(t, velerotest.Namespaces())
				h.AddItems(t, velerotest.Secrets())
				h.restorer.fileSystem = filesystem.NewFileSystem()
				h.restorer.resourcePriorities.HighPriorities = []string{"namespaces", "secrets"}
				source := &corev1api.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: metav1.ObjectMeta{
					Name: "a-source", UID: "source-old", OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: "source-root", UID: "source-root-old"}},
				}}
				target := source.DeepCopy()
				target.Name, target.UID = "z-target", "target-old"
				target.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: "target-root", UID: "target-root-old"}}
				require.NoError(t, h.KubeClient.Tracker().Add(&corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work"}}))
				if existing {
					require.NoError(t, h.KubeClient.Tracker().Add(&corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target.Name, UID: "target-live"}}))
				}
				gets, creates := 0, 0
				h.KubeClient.PrependReactor("get", "namespaces", func(action ktesting.Action) (bool, runtime.Object, error) {
					if action.(ktesting.GetAction).GetName() == target.Name {
						gets++
					}
					return false, nil, nil
				})
				h.KubeClient.PrependReactor("create", "namespaces", func(action ktesting.Action) (bool, runtime.Object, error) {
					ns := action.(ktesting.CreateAction).GetObject().(*corev1api.Namespace).DeepCopy()
					creates++
					ns.UID = "target-live"
					return true, ns, h.KubeClient.Tracker().Create(action.GetResource(), ns, "")
				})
				h.DynamicClient.PrependReactor("create", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
					obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
					obj.SetUID("child-live")
					return true, obj, h.DynamicClient.Tracker().Create(action.GetResource(), obj, action.GetNamespace())
				})
				// No namespaced item in z-target can repair a skipped Namespace registration.
				child := &corev1api.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{
					Name: "child", Namespace: "work", UID: "child-old", OwnerReferences: []metav1.OwnerReference{
						{APIVersion: "v1", Kind: "Namespace", Name: target.Name, UID: target.UID},
						{APIVersion: "v1", Kind: "Namespace", Name: source.Name, UID: source.UID},
					},
				}}
				var state *ownerref.OwnerRefRelinkState
				if active {
					scope := ownerref.NewScope()
					require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- kind: Namespace\n- kind: Secret"}}, true))
					state = ownerref.NewState(scope)
				}
				r := defaultRestore().Result()
				r.Spec.NamespaceMapping = map[string]string{source.Name: target.Name}
				warnings, errs := h.restorer.Restore(&Request{
					Restore: r, Backup: defaultBackup().Result(), Log: h.log, OwnerRefRelink: state,
					BackupReader: velerotest.NewTarWriter(t).AddItems("namespaces", source, target).AddItems("secrets", child).Done(),
				}, nil, nil)
				require.True(t, errs.IsEmpty(), "%+v", errs)
				require.True(t, warnings.IsEmpty(), "%+v", warnings)
				wantCreates := 1
				if existing {
					wantCreates = 0
				}
				assert.Equal(t, wantCreates, creates)
				if !active {
					assert.Equal(t, 1, gets, "dormant restores retain the target-existence cache behavior")
					return
				}
				assert.Equal(t, 2, gets, "each selected source Namespace must observe the shared destination")
				records, queue := state.Complete()
				for _, ns := range []*corev1api.Namespace{source, target} {
					require.Contains(t, records, ns.UID)
					assert.Equal(t, types.UID("target-live"), records[ns.UID].LiveUID)
				}
				namespaceRequests := 0
				for _, req := range queue {
					if req.Kind == "Namespace" {
						namespaceRequests++
						assert.Equal(t, target.Name, req.Name)
						assert.Equal(t, source.OwnerReferences, req.OriginalOwnerReferences, "only the creating source queues the Namespace")
						continue
					}
					resolved := resolveOwnerReferences(req, records, &warnings)
					require.Len(t, resolved, 1)
					assert.Equal(t, target.Name, resolved[0].Name)
					assert.Equal(t, types.UID("target-live"), resolved[0].UID)
					assert.Contains(t, fmt.Sprint(warnings), "parent name or GroupKind changed", "renamed Namespace parents remain omissions")
				}
				assert.Equal(t, creates, namespaceRequests, "existing or repeatedly ensured Namespaces are never queued again")
				require.Len(t, queue, namespaceRequests+1)
			})
		}
	}
}

func TestOwnerRefNamespaceCreateResponseIdentityAndRegistrationErrors(t *testing.T) {
	for _, additional := range []bool{false, true} {
		for _, mode := range []string{"create response", "missing UID", "corrupt archive", "parent-only warning"} {
			t.Run(fmt.Sprintf("%s/additional=%t", mode, additional), func(t *testing.T) {
				h := newHarness(t)
				h.AddItems(t, velerotest.Namespaces())
				h.AddItems(t, velerotest.Secrets())
				fs := &namespaceSourceFileSystem{Interface: filesystem.NewFileSystem()}
				h.restorer.fileSystem = fs
				scope := ownerref.NewScope()
				if mode != "parent-only warning" {
					require.NoError(t, scope.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{"inScope": "- kind: Namespace"}}, false))
				}
				state := ownerref.NewState(scope)
				ns := &corev1api.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: metav1.ObjectMeta{Name: "work", UID: "backup-work", OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: "root", UID: "root-old"}}}}
				h.KubeClient.PrependReactor("create", "namespaces", func(action ktesting.Action) (bool, runtime.Object, error) {
					created := action.(ktesting.CreateAction).GetObject().(*corev1api.Namespace).DeepCopy()
					created.UID = "created-work"
					if mode == "missing UID" {
						created.UID = ""
					}
					if mode == "corrupt archive" || mode == "parent-only warning" {
						fs.corrupt = true
					}
					// The cluster changes immediately after Create; registration must
					// preserve created-work instead of reading this replacement UID.
					live := created.DeepCopy()
					live.UID = "replacement-work"
					return true, created, h.KubeClient.Tracker().Add(live)
				})
				archive := velerotest.NewTarWriter(t).AddItems("namespaces", ns)
				r := defaultRestore().Result()
				var actions []riav2.RestoreItemAction
				if additional {
					// Force namespace creation through restoreItem's additional-item path.
					child := &corev1api.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: "child", Namespace: ns.Name}}
					outer := child.DeepCopy()
					outer.Name, outer.Namespace = "outer", "root"
					outer.Labels = map[string]string{"selected": "true"}
					archive.AddItems("secrets", child, outer)
					require.NoError(t, h.KubeClient.Tracker().Add(&corev1api.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "root", UID: "root-new"}}))
					r.Spec.IncludedResources = []string{"secrets"}
					r.Spec.LabelSelector = &metav1.LabelSelector{MatchLabels: outer.Labels}
					actions = append(actions, &pluggableAction{
						selector: velero.ResourceSelector{IncludedResources: []string{"secrets"}},
						executeFunc: func(input *velero.RestoreItemActionExecuteInput) (*velero.RestoreItemActionExecuteOutput, error) {
							out := &velero.RestoreItemActionExecuteOutput{UpdatedItem: input.Item}
							if input.Item.(*unstructured.Unstructured).GetName() == "outer" {
								out.AdditionalItems = []velero.ResourceIdentifier{{GroupResource: schema.GroupResource{Resource: "secrets"}, Namespace: "work", Name: "child"}}
							}
							return out, nil
						},
					})
				}
				warnings, errs := h.restorer.Restore(&Request{Restore: r, Backup: defaultBackup().Result(), Log: h.log, OwnerRefRelink: state, BackupReader: archive.Done()}, actions, nil)
				records, queue := state.Complete()
				if mode == "create response" || mode == "missing UID" {
					require.True(t, errs.IsEmpty(), "%+v", errs)
					require.True(t, warnings.IsEmpty(), "%+v", warnings)
					require.Len(t, queue, 1)
					if mode == "missing UID" {
						assert.Empty(t, queue[0].RestoredUID)
						assert.NotContains(t, records, ns.UID, "identities without live UIDs are not registered")
					} else {
						assert.Equal(t, types.UID("created-work"), queue[0].RestoredUID)
						assert.Equal(t, types.UID("created-work"), records[ns.UID].LiveUID)
					}
				} else {
					assert.Empty(t, queue)
					if mode == "parent-only warning" {
						assert.True(t, errs.IsEmpty(), "%+v", errs)
						assert.False(t, warnings.IsEmpty())
					} else {
						assert.False(t, errs.IsEmpty())
					}
				}
			})
		}
	}
}

// Corrupt only the registration read after the namespace Create. getNamespace
// reads the original file directly; unrelated backup items remain readable.
type namespaceSourceFileSystem struct {
	filesystem.Interface
	corrupt bool
}

func (fs *namespaceSourceFileSystem) ReadFile(path string) ([]byte, error) {
	if fs.corrupt && filepath.Base(path) == "work.json" && filepath.Base(filepath.Dir(path)) == "cluster" {
		return []byte("invalid-json"), nil
	}
	return fs.Interface.ReadFile(path)
}
