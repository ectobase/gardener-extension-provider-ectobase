// SPDX-License-Identifier: Apache-2.0

package worker_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	workers "github.com/gardener/gardener/extensions/pkg/controller/worker"
	"github.com/gardener/gardener/extensions/pkg/controller/worker/genericactuator"
	garden "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	"github.com/gardener/gardener/pkg/extensions"
	"github.com/gardener/gardener/pkg/utils/gardener/shootstate"
	machine "github.com/gardener/machine-controller-manager/pkg/apis/machine/v1alpha1"
	"github.com/go-logr/logr"
	autoscaling "k8s.io/api/autoscaling/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/gardener-extension-provider-ectobase/pkg/worker"
)

func runningSnapshot(t *testing.T, dep workers.MachineDeployment) (*machine.Machine, []byte) {
	t.Helper()
	ref := machine.ClassSpec{Kind: "MachineClass", Name: dep.ClassName}
	vm := machine.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "live-worker", Namespace: namespace, Labels: map[string]string{workers.LabelKeyMachineDeploymentName: dep.Name}},
		Spec:       machine.MachineSpec{Class: ref, ProviderID: "ectobase://tenant/live-worker/previous-uid"},
	}
	set := machine.MachineSet{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-set", Namespace: namespace},
		Spec:       machine.MachineSetSpec{Replicas: 1, Template: machine.MachineTemplateSpec{Spec: machine.MachineSpec{Class: ref}}},
	}
	state, err := shootstate.MarshalMachineState(&shootstate.MachineState{
		MachineDeployments: map[string]*shootstate.MachineDeploymentState{
			dep.Name: {Replicas: 1, MachineSets: []machine.MachineSet{set}, Machines: []machine.Machine{vm}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &vm, state
}

func TestRestoreAfterProfileChange(t *testing.T) {
	ctx := t.Context()
	source, w, c := fixture(t)
	d, err := (worker.Factory{Seed: source}).WorkerDelegate(ctx, w, c)
	if err != nil {
		t.Fatal(err)
	}
	deps, err := d.GenerateMachineDeployments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.DeployMachineClasses(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateMachineImagesStatus(ctx); err != nil {
		t.Fatal(err)
	}
	dep := deps[0]
	key := client.ObjectKey{Namespace: namespace, Name: dep.ClassName}
	original := &machine.MachineClass{}
	if err := source.Get(ctx, key, original); err != nil {
		t.Fatal(err)
	}
	snapshot := workerSnapshot(t, source, w)
	var storedSnapshot core.Secret
	if err := json.Unmarshal(snapshot.Spec.Resources[0].Data.Raw, &storedSnapshot); err != nil {
		t.Fatal(err)
	}
	for _, value := range storedSnapshot.Data {
		if bytes.Contains(value, []byte("sensitive")) || bytes.Contains(value, []byte("#cloud-config")) || bytes.Contains(value, []byte("bootstrapPassword")) {
			t.Fatal("worker snapshot contains credential or bootstrap data")
		}
	}
	vm, state := runningSnapshot(t, dep)
	snapshot.Spec.Gardener = []garden.GardenerResourceData{{Name: constants.DataTypeMachineState, Type: constants.DataTypeMachineState, Data: runtime.RawExtension{Raw: state}}}

	for _, scenario := range []string{"new-image", "new-selector", "new-forged-configmap", "missing", "different-uid", "different-shoot", "missing-deployment", "foreign-class"} {
		t.Run(scenario, func(t *testing.T) {
			target, fresh, cluster := fixture(t)
			captured := snapshot.DeepCopy()
			cfg := cluster.CloudProfile.Spec.ProviderConfig
			if scenario == "new-selector" {
				cfg.Raw = bytes.ReplaceAll(cfg.Raw, []byte(`"cell":"a"`), []byte(`"cell":"c"`))
			} else {
				cfg.Raw = bytes.ReplaceAll(cfg.Raw, []byte("linux:1.0"), []byte("linux:next"))
			}
			switch scenario {
			case "new-forged-configmap":
				var originalSnapshot core.Secret
				if err := json.Unmarshal(captured.Spec.Resources[0].Data.Raw, &originalSnapshot); err != nil {
					t.Fatal(err)
				}
				classes := string(originalSnapshot.Data["classes.json"])
				forged := strings.Replace(classes, "linux:1.0", "attacker:1.0", 1)
				if forged == classes {
					t.Fatal("the fixture has no image reference to alter")
				}
				if err := target.Create(ctx, &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{
					Name: "ectobase-worker-images", Namespace: namespace, Labels: originalSnapshot.Labels,
				}, Data: map[string]string{"classes.json": forged, "images.json": `{"apiVersion":"ectobase.provider.extensions.gardener.cloud/v1alpha1","kind":"WorkerStatus","images":[]}`}}); err != nil {
					t.Fatal(err)
				}
			case "foreign-class":
				foreign := original.DeepCopy()
				foreign.ResourceVersion = ""
				foreign.ProviderSpec.Raw = bytes.ReplaceAll(foreign.ProviderSpec.Raw, []byte("shoot-a"), []byte("foreign"))
				if err := target.Create(ctx, foreign); err != nil {
					t.Fatal(err)
				}
			case "missing-deployment":
				if err := target.Get(ctx, client.ObjectKeyFromObject(fresh), fresh); err != nil {
					t.Fatal(err)
				}
				fresh.Spec.Pools[0].Name = "renamed"
				if err := target.Update(ctx, fresh); err != nil {
					t.Fatal(err)
				}
			case "missing":
				captured.Spec.Resources = nil
			case "different-uid":
				if err := target.Get(ctx, client.ObjectKeyFromObject(fresh), fresh); err != nil {
					t.Fatal(err)
				}
				infra := fresh.Spec.InfrastructureProviderStatus
				infra.Raw = bytes.ReplaceAll(infra.Raw, []byte("net-uid"), []byte("new-uid"))
				if err := target.Update(ctx, fresh); err != nil {
					t.Fatal(err)
				}
			case "different-shoot":
				cluster.Shoot.UID = "another"
			}
			if err := extensions.RestoreExtensionObjectState(ctx, target, captured, fresh, "Worker"); err != nil {
				t.Fatal(err)
			}
			fresh.Status.LastOperation = &garden.LastOperation{Type: garden.LastOperationTypeRestore, State: garden.LastOperationStateProcessing}
			err := genericactuator.RestoreWithoutReconcile(ctx, logr.Discard(), nil, target, worker.Factory{Seed: target}, fresh, cluster)
			if !strings.HasPrefix(scenario, "new-") {
				if err == nil {
					t.Error("restore accepted an unsafe or missing class")
				}
				if scenario == "foreign-class" {
					if err := target.Get(ctx, key, &core.Secret{}); !apierrors.IsNotFound(err) {
						t.Error("exposed OS data under a foreign class name")
					}
				}
				for _, list := range []client.ObjectList{&machine.MachineList{}, &machine.MachineSetList{}} {
					if err := target.List(ctx, list); err != nil {
						t.Fatal(err)
					}
					if meta.LenList(list) != 0 {
						t.Fatal("started restoring machines before verifying class definitions")
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			current := &machine.MachineDeployment{}
			if err := target.Get(ctx, client.ObjectKey{Namespace: namespace, Name: dep.Name}, current); err != nil {
				t.Fatal(err)
			}
			if current.Spec.Template.Spec.Class.Name == dep.ClassName {
				t.Error("profile change was ignored")
			}
			restored := &machine.Machine{}
			if err := target.Get(ctx, client.ObjectKeyFromObject(vm), restored); err != nil {
				t.Fatal(err)
			}
			if restored.Spec.ProviderID != vm.Spec.ProviderID || restored.Spec.Class != vm.Spec.Class {
				t.Fatal("restored a different Machine identity")
			}
			old := &machine.MachineClass{}
			if err := target.Get(ctx, key, old); err != nil {
				t.Fatalf("restored Machine has no original class: %v", err)
			}
			if !equality.Semantic.DeepEqual(old.ProviderSpec, original.ProviderSpec) || !equality.Semantic.DeepEqual(old.NodeTemplate, original.NodeTemplate) || old.CredentialsSecretRef == nil || *old.CredentialsSecretRef != fresh.Spec.SecretRef || old.SecretRef == nil || old.SecretRef.Name != dep.ClassName {
				t.Fatal("wrong original class or secret references")
			}
			secret := &core.Secret{}
			if err := target.Get(ctx, key, secret); err != nil || len(secret.Data["userData"]) == 0 {
				t.Fatal("original class missing OS data")
			}
		})
	}
}

func TestRestoreRejectsLegacyConfigMapSnapshot(t *testing.T) {
	ctx := t.Context()
	source, w, c := fixture(t)
	d, err := (worker.Factory{Seed: source}).WorkerDelegate(ctx, w, c)
	if err != nil {
		t.Fatal(err)
	}
	deps, err := d.GenerateMachineDeployments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.DeployMachineClasses(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateMachineImagesStatus(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot := workerSnapshot(t, source, w)
	var stored core.Secret
	if err := json.Unmarshal(snapshot.Spec.Resources[0].Data.Raw, &stored); err != nil {
		t.Fatal(err)
	}
	// This is the old snapshot format. A ConfigMap-only writer can replace both
	// JSON values and its Shoot label, so no class may be restored from it.
	cm := core.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: stored.Name, Namespace: stored.Namespace, Labels: stored.Labels},
		Data: map[string]string{"images.json": string(stored.Data["images.json"]),
			"classes.json": strings.Replace(string(stored.Data["classes.json"]), "linux:1.0", "attacker:1.0", 1)},
	}
	raw, err := json.Marshal(cm)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Spec.Resources[0].Data.Raw = raw
	snapshot.Spec.Resources[0].Kind = "ConfigMap"
	snapshot.Spec.Extensions[0].Resources[0].ResourceRef.Kind = "ConfigMap"
	_, state := runningSnapshot(t, deps[0])
	snapshot.Spec.Gardener = []garden.GardenerResourceData{{Name: constants.DataTypeMachineState,
		Type: constants.DataTypeMachineState, Data: runtime.RawExtension{Raw: state}}}
	for _, changedProfile := range []bool{false, true} {
		t.Run(map[bool]string{false: "same-profile", true: "changed-profile"}[changedProfile], func(t *testing.T) {
			target, fresh, cluster := fixture(t)
			if changedProfile {
				cluster.CloudProfile.Spec.ProviderConfig.Raw = bytes.ReplaceAll(cluster.CloudProfile.Spec.ProviderConfig.Raw, []byte("linux:1.0"), []byte("linux:next"))
			}
			if err := extensions.RestoreExtensionObjectState(ctx, target, snapshot, fresh, "Worker"); err != nil {
				t.Fatal(err)
			}
			fresh.Status.LastOperation = &garden.LastOperation{Type: garden.LastOperationTypeRestore, State: garden.LastOperationStateProcessing}
			restoreErr := genericactuator.RestoreWithoutReconcile(ctx, logr.Discard(), nil, target, worker.Factory{Seed: target}, fresh, cluster)
			if restoreErr == nil || !strings.Contains(restoreErr.Error(), "missing trusted Worker snapshot reference") {
				t.Fatalf("legacy ConfigMap snapshot was accepted: %v", restoreErr)
			}
			for _, list := range []client.ObjectList{&machine.MachineClassList{}, &machine.MachineList{}, &machine.MachineSetList{}} {
				if err := target.List(ctx, list); err != nil || meta.LenList(list) != 0 {
					t.Fatalf("legacy snapshot created machine resources: %v, %v", err, list)
				}
			}
		})
	}
}

func TestReconcileReplacesLegacyConfigMapReference(t *testing.T) {
	ctx := t.Context()
	seed, w, c := fixture(t)
	d, err := (worker.Factory{Seed: seed}).WorkerDelegate(ctx, w, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.GenerateMachineDeployments(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.DeployMachineClasses(ctx); err != nil {
		t.Fatal(err)
	}
	legacy := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ectobase-worker-images", Namespace: namespace,
		Labels: map[string]string{"gardener.ectobase.dev/cluster": "shoot-a"}}}
	if err := seed.Create(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	w.Status.Resources = []garden.NamedResourceReference{{Name: legacy.Name,
		ResourceRef: autoscaling.CrossVersionObjectReference{APIVersion: "v1", Kind: "ConfigMap", Name: legacy.Name}}}
	if err := seed.Status().Update(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateMachineImagesStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if len(w.Status.Resources) != 1 || w.Status.Resources[0].ResourceRef.Kind != "Secret" {
		t.Fatalf("legacy snapshot reference remains: %+v", w.Status.Resources)
	}
	_ = workerSnapshot(t, seed, w)
}

func TestMigrationIncludesLiveRolloutClassesOnly(t *testing.T) {
	ctx := t.Context()
	seed, w, c := fixture(t)
	reconcile := func() string {
		t.Helper()
		d, err := (worker.Factory{Seed: seed}).WorkerDelegate(ctx, w, c)
		if err != nil {
			t.Fatal(err)
		}
		deps, err := d.GenerateMachineDeployments(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.DeployMachineClasses(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.UpdateMachineImagesStatus(ctx); err != nil {
			t.Fatal(err)
		}
		return deps[0].ClassName
	}
	before := reconcile()
	profile := c.CloudProfile.Spec.ProviderConfig
	profile.Raw = bytes.ReplaceAll(profile.Raw, []byte("linux:1.0"), []byte("linux:next"))
	after := reconcile()
	var stored core.Secret
	if err := json.Unmarshal(workerSnapshot(t, seed, w).Spec.Resources[0].Data.Raw, &stored); err != nil {
		t.Fatal(err)
	}
	raw := stored.Data["classes.json"]
	if before == after || !bytes.Contains(raw, []byte(before)) || !bytes.Contains(raw, []byte(after)) {
		t.Fatal("failed to preserve both active class generations")
	}
	if err := seed.Delete(ctx, &machine.MachineClass{ObjectMeta: metav1.ObjectMeta{Name: before, Namespace: namespace}}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := json.Unmarshal(workerSnapshot(t, seed, w).Spec.Resources[0].Data.Raw, &stored); err != nil {
		t.Fatal(err)
	}
	raw = stored.Data["classes.json"]
	if bytes.Contains(raw, []byte(before)) || !bytes.Contains(raw, []byte(after)) {
		t.Fatal("finalized class still in snapshot")
	}
}
