/*
Copyright the Velero contributors.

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

package resourcepolicies

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	velerov1api "github.com/velero-io/velero/pkg/apis/velero/v1"
	velerov2alpha1 "github.com/velero-io/velero/pkg/apis/velero/v2alpha1"
	. "github.com/velero-io/velero/test"
	. "github.com/velero-io/velero/test/e2e/test"
	"github.com/velero-io/velero/test/util/common"
	. "github.com/velero-io/velero/test/util/k8s"
	. "github.com/velero-io/velero/test/util/velero"
)

const (
	excludeGlobalConfigMap = "e2e-exclude-files-global"
	excludeImportantDB     = "important.db"
	excludeCacheFile       = "cache/session.tmp"
	excludeLogFile         = "logs/app.log"
	excludeKeepTmp         = "keep.tmp"
	excludeOtherTmp        = "other.tmp"
)

type ExcludeFilesCase struct {
	TestCase
	cmName              string
	createdGlobalPolicy bool
	yamlConfig          string
	globalYamlConfig    string
	snapshotMoveData    bool
	snapshotNoMoveData  bool
	expectBackupFail    bool
	presentFiles        []string
	absentFiles         []string
	filesToWrite        []string
}

var ExcludeFilesFSBackupTest = TestFunc(&ExcludeFilesCase{
	yamlConfig: `version: v1
volumePolicies:
- conditions:
    storageClass:
    - e2e-storage-class
  action:
    type: fs-backup
  exclude:
  - "/cache/*"
  - "*.log"
`,
	filesToWrite: []string{excludeImportantDB, excludeCacheFile, excludeLogFile},
	presentFiles: []string{excludeImportantDB},
	absentFiles:  []string{excludeCacheFile, excludeLogFile},
})

var ExcludeFilesCSIDataMoverTest = TestFunc(&ExcludeFilesCase{
	snapshotMoveData: true,
	yamlConfig: `version: v1
volumePolicies:
- conditions:
    storageClass:
    - e2e-storage-class
  action:
    type: snapshot
    parameters:
      dataMover: velero-fs
  exclude:
  - "/cache/*"
  - "*.log"
`,
	filesToWrite: []string{excludeImportantDB, excludeCacheFile, excludeLogFile},
	presentFiles: []string{excludeImportantDB},
	absentFiles:  []string{excludeCacheFile, excludeLogFile},
})

var ExcludeFilesBlockRejectTest = TestFunc(&ExcludeFilesCase{
	expectBackupFail: true,
	yamlConfig: `version: v1
volumePolicies:
- conditions:
    storageClass:
    - e2e-storage-class
  action:
    type: snapshot
    parameters:
      dataMover: velero-block
  exclude:
  - "*.tmp"
`,
})

var ExcludeFilesAdditiveTest = TestFunc(&ExcludeFilesCase{
	globalYamlConfig: `version: v1
volumePolicies:
- conditions:
    storageClass:
    - e2e-storage-class
  action:
    type: fs-backup
  exclude:
  - "*.tmp"
`,
	yamlConfig: `version: v1
volumePolicies:
- conditions:
    storageClass:
    - e2e-storage-class
  action:
    type: fs-backup
  exclude:
  - "*.log"
  - "!keep.tmp"
`,
	filesToWrite: []string{excludeImportantDB, excludeKeepTmp, excludeOtherTmp, excludeLogFile},
	presentFiles: []string{excludeImportantDB, excludeKeepTmp},
	absentFiles:  []string{excludeOtherTmp, excludeLogFile},
})

// ExcludeFilesSnapshotNoDataMoveTest covers the case where a snapshot action
// carries exclude on a backup without --snapshot-move-data, so exclusions cannot
// apply (no uploader runs). The backup must succeed as a plain CSI snapshot,
// warn that the patterns were not applied, and restore everything.
var ExcludeFilesSnapshotNoDataMoveTest = TestFunc(&ExcludeFilesCase{
	snapshotNoMoveData: true,
	yamlConfig: `version: v1
volumePolicies:
- conditions:
    storageClass:
    - e2e-storage-class
  action:
    type: snapshot
    parameters:
      dataMover: velero-fs
  exclude:
  - "/cache/*"
  - "*.log"
`,
	filesToWrite: []string{excludeImportantDB, excludeCacheFile, excludeLogFile},
	presentFiles: []string{excludeImportantDB, excludeCacheFile, excludeLogFile},
})

func (e *ExcludeFilesCase) Init() error {
	e.TestCase.Init()

	kind := "fs-backup"
	if e.snapshotMoveData {
		kind = "csi-datamover"
	}
	if e.expectBackupFail {
		kind = "block-reject"
	}
	if len(e.presentFiles) > 1 {
		kind = "additive"
	}
	if e.snapshotNoMoveData {
		kind = "snapshot-no-move"
	}

	e.CaseBaseName = "exclude-files-" + kind + "-" + e.UUIDgen
	e.BackupName = "backup-" + e.CaseBaseName
	e.RestoreName = "restore-" + e.CaseBaseName
	e.cmName = "cm-" + e.CaseBaseName
	e.NamespacesTotal = 1
	e.NSIncluded = &[]string{e.CaseBaseName}

	e.VeleroCfg.UseNodeAgent = true
	e.VeleroCfg.UseVolumeSnapshots = e.snapshotMoveData || e.snapshotNoMoveData

	e.BackupArgs = []string{
		"create", "--namespace", e.VeleroCfg.VeleroNamespace, "backup", e.BackupName,
		"--resource-policies-configmap", e.cmName,
		"--include-namespaces", e.CaseBaseName,
		"--wait",
	}
	switch {
	case e.snapshotMoveData:
		e.BackupArgs = append(e.BackupArgs,
			"--snapshot-volumes=true",
			"--default-volumes-to-fs-backup=false",
			"--snapshot-move-data=true",
		)
	case e.snapshotNoMoveData:
		// CSI snapshot without data movement: exclude cannot apply, the backup
		// must warn instead of silently capturing the full volume.
		e.BackupArgs = append(e.BackupArgs,
			"--snapshot-volumes=true",
			"--default-volumes-to-fs-backup=false",
		)
	default:
		e.BackupArgs = append(e.BackupArgs,
			"--default-volumes-to-fs-backup",
			"--snapshot-volumes=false",
		)
	}

	if e.expectBackupFail {
		e.RestoreArgs = nil
	} else {
		e.RestoreArgs = []string{
			"create", "--namespace", e.VeleroCfg.VeleroNamespace, "restore", e.RestoreName,
			"--from-backup", e.BackupName, "--wait",
		}
	}

	desc := "Exclude files from volume backup via Volume Policy"
	if e.expectBackupFail {
		desc = "Volume Policy exclude on velero-block is rejected"
	}
	e.TestMsg = &TestMSG{
		Desc:      desc,
		FailedMSG: "Failed exclude-files Volume Policy test " + kind,
		Text:      fmt.Sprintf("Should honor exclude patterns for backup %s", e.BackupName),
	}
	return nil
}

func (e *ExcludeFilesCase) CreateResources() error {
	if e.globalYamlConfig != "" {
		// This fixture runs on an isolated installation configured with the documented server flag.
		deployment, err := e.Client.ClientGo.AppsV1().Deployments(e.VeleroCfg.VeleroNamespace).Get(e.Ctx, "velero", metav1.GetOptions{})
		if err != nil {
			return err
		}
		configured := false
		for _, container := range deployment.Spec.Template.Spec.Containers {
			if container.Name == "velero" && slices.Contains(container.Args, "--global-backup-volume-policies-configmap="+excludeGlobalConfigMap) {
				configured = true
			}
		}
		if !configured {
			return fmt.Errorf("additive exclusion test requires a dedicated installation configured with --global-backup-volume-policies-configmap=%s", excludeGlobalConfigMap)
		}
		if err := CreateConfigMapFromYAMLData(e.Client.ClientGo, e.globalYamlConfig, excludeGlobalConfigMap, e.VeleroCfg.VeleroNamespace); err != nil {
			return err
		}
		e.createdGlobalPolicy = true
	}

	By(fmt.Sprintf("Create configmap %s in namespace %s", e.cmName, e.VeleroCfg.VeleroNamespace), func() {
		Expect(CreateConfigMapFromYAMLData(e.Client.ClientGo, e.yamlConfig, e.cmName, e.VeleroCfg.VeleroNamespace)).To(Succeed())
	})
	By(fmt.Sprintf("Waiting for configmap %s ready", e.cmName), func() {
		Expect(WaitForConfigMapComplete(e.Client.ClientGo, e.VeleroCfg.VeleroNamespace, e.cmName)).To(Succeed())
	})

	if e.expectBackupFail {
		By(fmt.Sprintf("Create namespace %s", e.CaseBaseName), func() {
			Expect(CreateNamespace(e.Ctx, e.Client, e.CaseBaseName)).To(Succeed())
		})
		return nil
	}

	namespace := e.CaseBaseName
	nsLabels := map[string]string{}
	if e.VeleroCfg.WorkerOS == common.WorkerOSWindows {
		nsLabels = map[string]string{
			"pod-security.kubernetes.io/enforce":         "privileged",
			"pod-security.kubernetes.io/enforce-version": "latest",
		}
	}
	By(fmt.Sprintf("Create namespace %s", namespace), func() {
		Expect(CreateNamespaceWithLabel(e.Ctx, e.Client, namespace, nsLabels)).To(Succeed())
	})

	volName := "vol-data"
	volList := PrepareVolumeList([]string{volName})
	By("Creating PVC", func() {
		pvcBuilder := NewPVC(namespace, "pvc-0").WithStorageClass(StorageClassName)
		Expect(CreatePvc(e.Client, pvcBuilder)).To(Succeed())
	})
	By("Creating deployment", func() {
		deployment := NewDeployment(
			e.CaseBaseName,
			namespace,
			1,
			map[string]string{"exclude-files": "exclude-files"},
			e.VeleroCfg.ImageRegistryProxy,
			e.VeleroCfg.WorkerOS,
		).WithVolume(volList).Result()
		deployment, err := CreateDeployment(e.Client.ClientGo, namespace, deployment)
		Expect(err).NotTo(HaveOccurred())
		Expect(WaitForReadyDeployment(e.Client.ClientGo, namespace, deployment.Name)).To(Succeed())
	})
	By("Writing files into the volume", func() {
		Expect(e.writeFiles(namespace, volName)).To(Succeed())
	})
	return nil
}

func (e *ExcludeFilesCase) Backup() error {
	if !e.expectBackupFail {
		if err := e.TestCase.Backup(); err != nil {
			return err
		}
		return e.verifyTransport()
	}

	veleroCfg := e.GetTestCase().VeleroCfg
	By("Start backup expected to fail validation ......", func() {
		Expect(VeleroBackupExec(e.Ctx, veleroCfg.VeleroCLI, veleroCfg.VeleroNamespace, e.BackupName, e.BackupArgs)).NotTo(Succeed())
	})
	var backup velerov1api.Backup
	if err := e.Client.Kubebuilder.Get(e.Ctx, client.ObjectKey{Namespace: e.VeleroCfg.VeleroNamespace, Name: e.BackupName}, &backup); err != nil {
		return err
	}
	Expect(backup.Status.Phase).To(Equal(velerov1api.BackupPhaseFailedValidation))
	Expect(strings.Join(backup.Status.ValidationErrors, " ")).To(ContainSubstring("exclude is not supported for data mover"))

	return nil
}

func (e *ExcludeFilesCase) verifyTransport() error {
	var backup velerov1api.Backup
	key := client.ObjectKey{Namespace: e.VeleroCfg.VeleroNamespace, Name: e.BackupName}
	if err := e.Client.Kubebuilder.Get(e.Ctx, key, &backup); err != nil {
		return err
	}
	Expect(backup.Status.Phase).To(Equal(velerov1api.BackupPhaseCompleted))
	options := []client.ListOption{client.InNamespace(key.Namespace), client.MatchingLabels{velerov1api.BackupNameLabel: key.Name}}
	expected := []string{"/cache/*", "*.log"}
	if e.globalYamlConfig != "" {
		expected = []string{"*.tmp", "*.log", "!keep.tmp"}
	}
	var encoded string
	if e.snapshotMoveData || e.snapshotNoMoveData {
		var uploads velerov2alpha1.DataUploadList
		if err := e.Client.Kubebuilder.List(e.Ctx, &uploads, options...); err != nil {
			return err
		}
		if e.snapshotNoMoveData {
			Expect(uploads.Items).To(BeEmpty())
			return nil
		}
		Expect(uploads.Items).To(HaveLen(1))
		encoded = uploads.Items[0].Spec.DataMoverConfig["Exclude"]
	} else {
		var backups velerov1api.PodVolumeBackupList
		if err := e.Client.Kubebuilder.List(e.Ctx, &backups, options...); err != nil {
			return err
		}
		Expect(backups.Items).To(HaveLen(1))
		encoded = backups.Items[0].Spec.UploaderSettings["Exclude"]
	}
	var actual []string
	Expect(json.Unmarshal([]byte(encoded), &actual)).To(Succeed())
	Expect(actual).To(Equal(expected))
	logs, err := backupLogsOutput(e.Ctx, e.VeleroCfg.VeleroCLI, key.Namespace, key.Name)
	if err != nil {
		return err
	}
	Expect(logs).To(ContainSubstring("effective data mover: velero-fs"))
	for _, pattern := range expected {
		Expect(logs).To(ContainSubstring(pattern))
	}
	return nil
}

func (e *ExcludeFilesCase) Verify() error {
	if e.expectBackupFail {
		return nil
	}

	ns := e.CaseBaseName
	By(fmt.Sprintf("Verify pod data in namespace %s", ns), func() {
		Expect(WaitForReadyDeployment(e.Client.ClientGo, ns, e.CaseBaseName)).To(Succeed())
		podList, err := ListPods(e.Ctx, e.Client, ns)
		Expect(err).NotTo(HaveOccurred())
		Expect(podList.Items).NotTo(BeEmpty())
		volName := "vol-data"
		for _, pod := range podList.Items {
			for _, want := range e.presentFiles {
				exist, err := FileExistInPV(e.Ctx, ns, pod.Name, "container-busybox", volName, want, e.VeleroCfg.WorkerOS)
				Expect(err).NotTo(HaveOccurred(), "failed checking present file %s", want)
				Expect(exist).To(BeTrue(), "expected file %s to be present after restore", want)
			}
			for _, skip := range e.absentFiles {
				exist, err := FileExistInPV(e.Ctx, ns, pod.Name, "container-busybox", volName, skip, e.VeleroCfg.WorkerOS)
				Expect(err).NotTo(HaveOccurred(), "failed checking absent file %s", skip)
				Expect(exist).To(BeFalse(), "expected file %s to be absent after restore", skip)
			}
		}
	})

	if e.snapshotNoMoveData {
		By("Verify the backup warns that exclude patterns were not applied", func() {
			warnings, err := backupWarnings(e.Ctx, e.VeleroCfg.VeleroCLI, e.VeleroCfg.VeleroNamespace, e.BackupName)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeNumerically(">", 0), "expected backup warnings for unapplied exclude patterns")

			logs, err := backupLogsOutput(e.Ctx, e.VeleroCfg.VeleroCLI, e.VeleroCfg.VeleroNamespace, e.BackupName)
			Expect(err).NotTo(HaveOccurred())
			Expect(logs).To(ContainSubstring("does not have SnapshotMoveData enabled"),
				"expected the backup log to explain why exclude patterns were not applied")
		})
	}
	return nil
}

func (e *ExcludeFilesCase) Clean() error {
	if CurrentSpecReport().Failed() && e.VeleroCfg.FailFast {
		fmt.Println("Test case failed and fail fast is enabled. Skip resource clean up.")
		return nil
	}
	if e.createdGlobalPolicy {
		Expect(DeleteConfigMap(e.Client.ClientGo, e.VeleroCfg.VeleroNamespace, excludeGlobalConfigMap)).To(Succeed())
		e.createdGlobalPolicy = false
	}
	_ = DeleteConfigMap(e.Client.ClientGo, e.VeleroCfg.VeleroNamespace, e.cmName)
	return errors.Join(CleanupNamespaces(e.Ctx, e.Client, e.CaseBaseName), DeleteBackups(e.Ctx, []string{e.BackupName}, &e.VeleroCfg))
}

func (e *ExcludeFilesCase) writeFiles(namespace, volName string) error {
	podList, err := ListPods(e.Ctx, e.Client, namespace)
	if err != nil {
		return err
	}
	for _, pod := range podList.Items {
		dirs := map[string]struct{}{}
		for _, f := range e.filesToWrite {
			if i := strings.LastIndex(f, "/"); i >= 0 {
				dirs[f[:i]] = struct{}{}
			}
		}
		for dir := range dirs {
			if err := mkdirInPod(namespace, pod.Name, "container-busybox", volName, dir, e.VeleroCfg.WorkerOS); err != nil {
				return err
			}
		}
		for _, f := range e.filesToWrite {
			if err := CreateFileToPod(
				namespace,
				pod.Name,
				"container-busybox",
				volName,
				f,
				"",
				e.VeleroCfg.WorkerOS,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func mkdirInPod(namespace, podName, containerName, volume, dir, workerOS string) error {
	path := fmt.Sprintf("/%s/%s", volume, dir)
	shell, param, cmd := "/bin/sh", "-c", fmt.Sprintf("mkdir -p %s", path)
	if workerOS == common.WorkerOSWindows {
		path = fmt.Sprintf("C:\\%s\\%s", volume, strings.ReplaceAll(dir, "/", "\\"))
		shell, param, cmd = "cmd", "/c", fmt.Sprintf("mkdir %s", path)
	}
	arg := []string{"exec", "-n", namespace, "-c", containerName, podName, "--", shell, param, cmd}
	return exec.CommandContext(context.Background(), "kubectl", arg...).Run()
}

// backupWarnings returns the warning count recorded on the Backup CR status.
func backupWarnings(ctx context.Context, veleroCLI, veleroNamespace, backupName string) (int, error) {
	args := []string{"--namespace", veleroNamespace, "backup", "get", backupName, "-o", "json"}
	out, err := exec.CommandContext(ctx, veleroCLI, args...).Output()
	if err != nil {
		return 0, err
	}
	var b struct {
		Status struct {
			Warnings int `json:"warnings"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &b); err != nil {
		return 0, err
	}
	return b.Status.Warnings, nil
}

// backupLogsOutput returns the server-side backup log (velero backup logs).
func backupLogsOutput(ctx context.Context, veleroCLI, veleroNamespace, backupName string) (string, error) {
	args := []string{"--namespace", veleroNamespace, "backup", "logs", backupName}
	out, err := exec.CommandContext(ctx, veleroCLI, args...).Output()
	return string(out), err
}
