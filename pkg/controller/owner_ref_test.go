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

package controller

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	snapshotv1api "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1api "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/velero-io/velero/internal/hook"
	"github.com/velero-io/velero/internal/ownerref"
	"github.com/velero-io/velero/internal/volume"
	velerov1api "github.com/velero-io/velero/pkg/apis/velero/v1"
	"github.com/velero-io/velero/pkg/builder"
	"github.com/velero-io/velero/pkg/itemoperation"
	"github.com/velero-io/velero/pkg/itemoperationmap"
	"github.com/velero-io/velero/pkg/metrics"
	persistencemocks "github.com/velero-io/velero/pkg/persistence/mocks"
	"github.com/velero-io/velero/pkg/plugin/clientmgmt"
	"github.com/velero-io/velero/pkg/plugin/framework"
	pluginmocks "github.com/velero-io/velero/pkg/plugin/mocks"
	"github.com/velero-io/velero/pkg/plugin/velero"
	riav2mocks "github.com/velero-io/velero/pkg/plugin/velero/mocks/restoreitemaction/v2"
	pkgrestore "github.com/velero-io/velero/pkg/restore"
	velerotest "github.com/velero-io/velero/pkg/test"
	"github.com/velero-io/velero/pkg/util/logging"
	"github.com/velero-io/velero/pkg/util/results"
)

func TestOwnerRefControllerConfigurationActivation(t *testing.T) {
	for _, tc := range []struct {
		name, baselineName      string
		baseline, delta         map[string]string
		unselectedBaseline      map[string]string
		missingDelta            bool
		wantActive, wantWarning bool
		wantPVC, wantNamespace  bool
		wantJob                 bool
		expected                string
	}{
		{name: "unconfigured"},
		{name: "unselected example baseline", unselectedBaseline: map[string]string{"inScope": "- group: example.io"}},
		{name: "unselected invalid example baseline", unselectedBaseline: map[string]string{"inScope": "["}},
		{name: "per-restore ignores invalid example baseline", unselectedBaseline: map[string]string{"inScope": "["}, delta: map[string]string{"inScope": "- kind: Namespace"}, wantActive: true, wantNamespace: true},
		{name: "explicit example baseline", baselineName: "velero-ownerref-config", baseline: map[string]string{"inScope": "- group: example.io"}, wantActive: true},
		{name: "custom baseline", baselineName: "custom", baseline: map[string]string{"inScope": "- group: example.io"}, wantActive: true},
		{name: "per-restore only", delta: map[string]string{"inScope": "- kind: Namespace"}, wantActive: true, wantNamespace: true},
		{name: "combined", baseline: map[string]string{"inScope": "- kind: PersistentVolumeClaim"}, delta: map[string]string{"inScope": "- kind: Namespace"}, wantActive: true, wantPVC: true, wantNamespace: true},
		{name: "PVC baseline", baseline: map[string]string{"inScope": "- kind: PersistentVolumeClaim"}, wantActive: true, wantPVC: true},
		{name: "Job baseline", baseline: map[string]string{"inScope": "- group: batch\n  kind: Job"}, wantActive: true, wantJob: true},
		{name: "Job per-restore", delta: map[string]string{"inScope": "- group: batch\n  kind: Job"}, wantActive: true, wantJob: true},
		{name: "batch group", baseline: map[string]string{"inScope": "- group: batch"}, wantActive: true, wantJob: true},
		{name: "Job excluded", baseline: map[string]string{"inScope": "- group: batch\n  kind: Job"}, delta: map[string]string{"outOfScope": "- group: batch\n  kind: Job"}},
		{name: "Namespace baseline", baseline: map[string]string{"inScope": "- kind: Namespace"}, wantActive: true, wantNamespace: true},
		{name: "Namespace baseline excluded", baseline: map[string]string{"inScope": "- kind: Namespace"}, delta: map[string]string{"outOfScope": "- kind: Namespace"}},
		{name: "invalid baseline", baseline: map[string]string{"inScope": "["}, expected: "invalid"},
		{name: "invalid per-restore", delta: map[string]string{"inScope": "["}, expected: "invalid"},
		{name: "missing per-restore", missingDelta: true, expected: "load ownerRefConfigMap"},
		{name: "empty baseline", baseline: map[string]string{}},
		{name: "empty per-restore", delta: map[string]string{}},
		{name: "all excluded", baseline: map[string]string{"inScope": "- group: example.io"}, delta: map[string]string{"outOfScope": "- group: example.io"}},
		{name: "missing custom baseline", baselineName: "absent", wantWarning: true},
		{name: "missing custom baseline with per-restore", baselineName: "absent", delta: map[string]string{"inScope": "- kind: Namespace"}, wantActive: true, wantWarning: true, wantNamespace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := velerotest.NewFakeControllerRuntimeClient(t)
			backup := defaultBackup().StorageLocation("default").Phase(velerov1api.BackupPhaseCompleted).Result()
			location := builder.ForBackupStorageLocation("velero", "default").Provider("cloud").Bucket("bucket").Phase(velerov1api.BackupStorageLocationPhaseAvailable).Result()
			require.NoError(t, c.Create(t.Context(), backup))
			require.NoError(t, c.Create(t.Context(), location))
			baselineName := tc.baselineName
			if tc.baseline != nil && baselineName == "" {
				baselineName = "baseline"
			}
			if tc.baseline != nil {
				require.NoError(t, c.Create(t.Context(), &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: baselineName, Namespace: "velero"}, Data: tc.baseline}))
			}
			if tc.unselectedBaseline != nil {
				require.NoError(t, c.Create(t.Context(), &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "velero-ownerref-config", Namespace: "velero"}, Data: tc.unselectedBaseline}))
			}
			if tc.delta != nil {
				require.NoError(t, c.Create(t.Context(), &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "delta", Namespace: "velero"}, Data: tc.delta}))
			}
			r := &restoreReconciler{ctx: t.Context(), namespace: "velero", kbClient: c, logger: velerotest.NewLogger(), ownerRefConfigMap: baselineName}
			restore := builder.ForRestore("velero", "restore").Backup(backup.Name).Result()
			if tc.delta != nil || tc.missingDelta {
				restore.Spec.OwnerRefConfigMap = &corev1api.TypedLocalObjectReference{Kind: "ConfigMap", Name: "delta"}
			}
			info, _, _ := r.validateAndComplete(t.Context(), restore)
			if tc.expected != "" {
				assert.Contains(t, fmt.Sprint(restore.Status.ValidationErrors), tc.expected)
				assert.Nil(t, info.ownerRefState)
				return
			}
			assert.Empty(t, restore.Status.ValidationErrors)
			assert.Equal(t, tc.wantWarning, !info.ownerRefWarnings.IsEmpty())
			if !tc.wantActive {
				assert.Nil(t, info.ownerRefState, "dormant restores must not allocate UID registration state")
				return
			}
			require.NotNil(t, info.ownerRefState)
			assert.Equal(t, tc.wantPVC, info.ownerRefState.Scope.IsInScope(schema.GroupVersionKind{Kind: "PersistentVolumeClaim"}))
			assert.Equal(t, tc.wantNamespace, info.ownerRefState.Scope.IsInScope(schema.GroupVersionKind{Kind: "Namespace"}))
			assert.Equal(t, tc.wantJob, info.ownerRefState.Scope.IsInScope(schema.GroupVersionKind{Group: "batch", Kind: "Job"}))
		})
	}
}

// Model resource registration and item operations during synchronous restore;
// the controller owns relinking, results persistence, and phase transitions.
type ownerRefOperationRestorer struct {
	fakeRestorer
	operations []*itemoperation.RestoreOperation
	register   func(*pkgrestore.Request)
}

func (r *ownerRefOperationRestorer) RestoreWithResolvers(req *pkgrestore.Request, resolver framework.RestoreItemActionResolverV2, getter pkgrestore.VolumeSnapshotterGetter) (results.Result, results.Result) {
	*req.GetItemOperationsList() = r.operations
	if r.register != nil {
		r.register(req)
	}
	return results.Result{}, results.Result{}
}

func TestOwnerRefSingleStageResultsSurviveAsyncAndFinalization(t *testing.T) {
	for _, async := range []bool{false, true} {
		for _, failure := range []string{"", "forbidden", "mixed", "exhausted", "deadline", "unconfigured", "empty selection", "missing baseline"} {
			t.Run(fmt.Sprintf("async=%t/failure=%s", async, failure), func(t *testing.T) {
				dormant := failure == "unconfigured" || failure == "empty selection" || failure == "missing baseline"
				relinkFailed := !dormant && failure != ""
				logger := velerotest.NewLogger()
				c := velerotest.NewFakeControllerRuntimeClient(t)
				backup := defaultBackup().StorageLocation("default").Phase(velerov1api.BackupPhaseCompleted).Result()
				location := builder.ForBackupStorageLocation("velero", "default").Provider("cloud").Bucket("bucket").Phase(velerov1api.BackupStorageLocationPhaseAvailable).Result()
				restore := builder.ForRestore("velero", "restore").Backup(backup.Name).Phase(velerov1api.RestorePhaseNew).Result()
				restore.Spec.ItemOperationTimeout = metav1.Duration{Duration: time.Hour}
				child := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "child", Namespace: "work", UID: "child-live"}}
				scope := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "baseline", Namespace: "velero"}, Data: map[string]string{"inScope": "- kind: ConfigMap"}}
				if failure == "empty selection" {
					scope.Data = nil
				}
				objects := []client.Object{backup, location, restore, child}
				if failure == "mixed" {
					objects = append(objects, &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "successful-child", Namespace: "work", UID: "successful-live"}})
				}
				if failure == "unconfigured" {
					objects = append(objects, &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "velero-ownerref-config", Namespace: "velero"}, Data: scope.Data})
				}
				if !dormant || failure == "empty selection" {
					objects = append(objects, scope)
				}
				for _, obj := range objects {
					require.NoError(t, c.Create(t.Context(), obj))
				}
				patches := 0
				api := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					Patch: func(ctx context.Context, base client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == "successful-child" && obj.GetNamespace() == child.Namespace {
							patches++
						}
						if obj.GetName() == child.Name && obj.GetNamespace() == child.Namespace {
							patches++
							switch failure {
							case "forbidden", "mixed":
								return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, child.Name, fmt.Errorf("denied"))
							case "exhausted":
								return apierrors.NewServiceUnavailable("busy")
							case "deadline":
								<-ctx.Done()
								return ctx.Err()
							}
						}
						return base.Patch(ctx, obj, p, opts...)
					},
					Create: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						t.Errorf("relinking must not create checkpoint objects: %T %s", obj, obj.GetName())
						return base.Create(ctx, obj, opts...)
					},
				})

				var operations []*itemoperation.RestoreOperation
				if async {
					operations = []*itemoperation.RestoreOperation{{Spec: itemoperation.RestoreOperationSpec{OperationID: "volume-op", RestoreItemAction: "volume-plugin"}, Status: itemoperation.OperationStatus{Phase: itemoperation.OperationPhaseInProgress, Created: ptr.To(metav1.Now())}}}
				}
				manager := &pluginmocks.Manager{}
				manager.On("GetRestoreItemActionsV2").Return(nil, nil)
				manager.On("CleanupClients")
				if async {
					action := &riav2mocks.RestoreItemAction{}
					action.On("Progress", "volume-op", mock.Anything).Return(velero.OperationProgress{Completed: false}, nil).Once()
					action.On("Progress", "volume-op", mock.Anything).Return(velero.OperationProgress{Completed: true}, nil).Once()
					manager.On("GetRestoreItemActionV2", "volume-plugin").Return(action, nil)
				}
				store := &persistencemocks.BackupStore{}
				store.On("GetBackupContents", backup.Name).Return(io.NopCloser(strings.NewReader("backup")), nil)
				store.On("GetBackupVolumeSnapshots", backup.Name).Return([]*volume.Snapshot{}, nil)
				store.On("GetCSIVolumeSnapshots", backup.Name).Return([]*snapshotv1api.VolumeSnapshot{}, nil)
				store.On("GetBackupVolumeInfos", backup.Name).Return([]*volume.BackupVolumeInfo{}, nil)
				store.On("PutRestoreLog", backup.Name, restore.Name, mock.Anything).Return(nil)
				var saved map[string]results.Result
				store.On("PutRestoreResults", backup.Name, restore.Name, mock.Anything).Run(func(args mock.Arguments) {
					gz, err := gzip.NewReader(args.Get(2).(io.Reader))
					require.NoError(t, err)
					require.NoError(t, json.NewDecoder(gz).Decode(&saved))
					require.NoError(t, gz.Close())
				}).Return(nil)
				store.On("PutRestoredResourceList", restore.Name, mock.Anything).Return(nil)
				store.On("PutRestoreItemOperations", restore.Name, mock.Anything).Return(nil)
				store.On("PutRestoreVolumeInfo", restore.Name, mock.Anything).Return(nil)
				store.On("PutRestoreMetadata", restore.Name, mock.Anything).Return(nil)
				store.On("GetRestoreItemOperations", restore.Name).Return(operations, nil)
				store.On("GetRestoreVolumeInfos", restore.Name).Return([]*volume.RestoreVolumeInfo{}, nil)
				store.On("GetRestoredResourceList", restore.Name).Return(map[string][]string{}, nil)
				factory := func(logrus.FieldLogger) clientmgmt.Manager { return manager }
				getter := NewFakeSingleObjectBackupStoreGetter(store)
				relinkTimeout := time.Second
				resourceTimeout := time.Hour
				if failure == "" {
					resourceTimeout = time.Nanosecond
				}
				if failure == "deadline" {
					relinkTimeout = 20 * time.Millisecond
				}
				restoreCalls := 0
				r := NewRestoreReconciler(t.Context(), "velero", &ownerRefOperationRestorer{operations: operations, register: func(req *pkgrestore.Request) {
					restoreCalls++
					if dormant {
						assert.Nil(t, req.OwnerRefRelink, "no UID map or child queue may be passed to a dormant restore")
						return
					}
					require.NotNil(t, req.OwnerRefRelink)
					req.OwnerRefRelink.Register("parent-backup", ownerref.UIDMappingRecord{LiveUID: "parent-live", GroupKind: schema.GroupKind{Kind: "ConfigMap"}, APIVersion: "v1", Name: "parent", Namespace: "work"})
					req.OwnerRefRelink.Enqueue(ownerref.OwnerPatchRequest{Version: "v1", Kind: "ConfigMap", Namespace: "work", Name: child.Name, RestoredUID: child.UID, OriginalOwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "parent", UID: "parent-backup"}}})
					if failure == "mixed" {
						req.OwnerRefRelink.Enqueue(ownerref.OwnerPatchRequest{Version: "v1", Kind: "ConfigMap", Namespace: "work", Name: "successful-child", RestoredUID: "successful-live", OriginalOwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "parent", UID: "parent-backup"}}})
					}
				}}, c, logger, logrus.InfoLevel, factory, getter, metrics.NewServerMetrics(), logging.FormatText, time.Hour, time.Hour, false, api, resourceTimeout, relinkTimeout, "")
				if !dormant || failure == "empty selection" {
					r.ownerRefConfigMap = scope.Name
				} else if failure == "missing baseline" {
					r.ownerRefConfigMap = "absent"
				}
				key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(restore)}
				_, err := r.Reconcile(t.Context(), key)
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), key.NamespacedName, restore))
				expectedErrors := 0
				if relinkFailed {
					expectedErrors = 2
				}
				assert.Equal(t, expectedErrors, restore.Status.Errors)
				savedErrors := saved["errors"]
				assert.Equal(t, !relinkFailed, savedErrors.IsEmpty(), "%+v", saved)
				savedWarnings := saved["warnings"]
				assert.Equal(t, failure != "missing baseline", savedWarnings.IsEmpty(), "%+v", saved)
				if dormant {
					assert.Zero(t, patches, "dormant restores must never execute relinking PATCHes")
				}
				if failure == "" || failure == "mixed" {
					assert.Equal(t, 1, restore.Status.OwnerRefsRelinked)
				} else {
					assert.Zero(t, restore.Status.OwnerRefsRelinked)
				}
				if async {
					expectedPhase := velerov1api.RestorePhaseWaitingForPluginOperations
					if relinkFailed {
						expectedPhase = velerov1api.RestorePhaseWaitingForPluginOperationsPartiallyFailed
					}
					assert.Equal(t, expectedPhase, restore.Status.Phase)
				} else {
					expectedPhase := velerov1api.RestorePhaseFinalizing
					if relinkFailed {
						expectedPhase = velerov1api.RestorePhaseFinalizingPartiallyFailed
					}
					assert.Equal(t, expectedPhase, restore.Status.Phase)
				}
				_, err = r.Reconcile(t.Context(), key)
				require.NoError(t, err)
				assert.Equal(t, 1, restoreCalls, "later reconciliation must not replay synchronous restore")
				patchesBeforeAsync := patches
				countBeforeAsync := restore.Status.OwnerRefsRelinked
				if async {
					reconciler := NewRestoreOperationsReconciler(logger, "velero", c, time.Second, factory, getter, metrics.NewServerMetrics(), itemoperationmap.NewRestoreItemOperationsMap())
					_, err := reconciler.Reconcile(t.Context(), key)
					require.NoError(t, err)
				}
				assert.Equal(t, patchesBeforeAsync, patches, "async processing must not replay relinking")
				patchesBeforeFinalization := patches
				finalizer := NewRestoreFinalizerReconciler(logger, "velero", c, factory, getter, metrics.NewServerMetrics(), api, hook.NewMultiHookTracker(), time.Second)
				_, err = finalizer.Reconcile(t.Context(), key)
				require.NoError(t, err)
				loaded := &velerov1api.Restore{}
				require.NoError(t, c.Get(t.Context(), key.NamespacedName, loaded))
				expectedFinal := velerov1api.RestorePhaseCompleted
				if relinkFailed {
					expectedFinal = velerov1api.RestorePhasePartiallyFailed
				}
				assert.Equal(t, countBeforeAsync, loaded.Status.OwnerRefsRelinked, "completion must preserve acknowledged successful-child counts")
				assert.Equal(t, expectedFinal, loaded.Status.Phase)
				assert.Equal(t, expectedErrors, loaded.Status.Errors, "successful async/finalization must retain relink failures")
				assert.Equal(t, patchesBeforeFinalization, patches, "finalization must not replay relinking")
			})
		}
	}
}
