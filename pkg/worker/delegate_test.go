// SPDX-License-Identifier: Apache-2.0

package worker_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	evpn "github.com/ectobase/ectobase-provider-evpn/api/v1alpha1"
	"github.com/ectobase/ectobase/client-go/clientset/versioned/fake"
	"github.com/gardener/gardener/extensions/pkg/controller"
	garden "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	ext "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	"github.com/gardener/gardener/pkg/extensions"
	machine "github.com/gardener/machine-controller-manager/pkg/apis/machine/v1alpha1"
	mcm "github.com/gardener/machine-controller-manager/pkg/util/provider/driver"
	"github.com/go-logr/logr"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	seedfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ectobase/gardener-extension-provider-ectobase/pkg/worker"
	"github.com/ectobase/machine-controller-manager-provider-ectobase/pkg/driver"
	"github.com/ectobase/machine-controller-manager-provider-ectobase/pkg/provider"
)

const namespace = "shoot--demo--test"

func fixture(t *testing.T) (client.Client, *ext.Worker, *controller.Cluster) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{core.AddToScheme, apps.AddToScheme, ext.AddToScheme, machine.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	w := &ext.Worker{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: namespace}, Spec: ext.WorkerSpec{
		DefaultSpec: ext.DefaultSpec{Type: "ectobase"}, SecretRef: core.SecretReference{Name: "cloudprovider", Namespace: namespace}, Region: "lab",
		InfrastructureProviderStatus: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"ectobase.provider.extensions.gardener.cloud/v1alpha1","kind":"InfrastructureStatus","namespace":"tenant","network":"blue","networkUID":"net-uid","networkClass":"evpn","managed":false,"mtu":1450}`)},
		Pools: []ext.WorkerPool{{Name: "pool", MachineType: "small", Minimum: 3, Maximum: 5, MaxSurge: intstr.FromInt32(2), MaxUnavailable: intstr.FromInt32(0),
			Zones: []string{"lab-a", "lab-b"}, MachineImage: ext.MachineImage{Name: "gardenlinux", Version: "1.0.0"}, Volume: &ext.Volume{Type: ptr.To("ceph"), Size: "20Gi"},
			NodeAgentSecretName: ptr.To("agent"), Labels: map[string]string{"custom": "label"}, UserDataSecretRef: core.SecretKeySelector{LocalObjectReference: core.LocalObjectReference{Name: "os"}, Key: "cloud-config"},
		}},
	}}
	c := &controller.Cluster{
		Shoot: &garden.Shoot{ObjectMeta: metav1.ObjectMeta{UID: "shoot-a"}, Status: garden.ShootStatus{TechnicalID: namespace}},
		CloudProfile: &garden.CloudProfile{Spec: garden.CloudProfileSpec{
			MachineTypes: []garden.MachineType{{Name: "small", CPU: resource.MustParse("2"), Memory: resource.MustParse("4Gi")}},
			Regions:      []garden.Region{{Name: "lab", Zones: []garden.AvailabilityZone{{Name: "lab-a"}, {Name: "lab-b"}}}},
			ProviderConfig: &runtime.RawExtension{Raw: []byte(`{
 "apiVersion":"ectobase.provider.extensions.gardener.cloud/v1alpha1","kind":"CloudProfileConfig",
 "images":[{"name":"gardenlinux","version":"1.0.0","architecture":"amd64","reference":"registry.example.org/images/linux:1.0","pullSecret":"images"}],
 "zones":[{"region":"lab","name":"lab-a","cellSelector":{"cell":"a"}},{"region":"lab","name":"lab-b","cellSelector":{"cell":"b"}}]}`)},
		}},
	}
	data := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "os", Namespace: namespace}, Data: map[string][]byte{"cloud-config": []byte("#cloud-config\n# example")}}
	creds := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cloudprovider", Namespace: namespace}, Data: map[string][]byte{
		"endpoint": []byte("https://central.example.org"), "namespace": []byte("tenant"), "token": []byte("sensitive"),
		"bootstrapRepository": []byte("registry.example.org/config"), "bootstrapUsername": []byte("writer"), "bootstrapPassword": []byte("password"), "bootstrapPullSecret": []byte("reader"),
	}}
	seed := seedfake.NewClientBuilder().WithScheme(scheme).WithObjects(w, data, creds).WithStatusSubresource(w).Build()
	return seed, w, c
}

type registry struct{}

func (registry) Publish(context.Context, provider.Identity, []byte) (string, error) {
	return "registry.example.org/config@sha256:" + strings.Repeat("a", 64), nil
}
func (registry) Delete(context.Context, provider.Identity, string) error { return nil }

func TestWorkerClassesDriveEctobaseAcrossZones(t *testing.T) {
	seed, w, c := fixture(t)
	ctx := t.Context()
	d, err := (worker.Factory{Seed: seed}).WorkerDelegate(ctx, w, c)
	if err != nil {
		t.Fatal(err)
	}
	deps, err := d.GenerateMachineDeployments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(deps) != 2 || deps[0].Minimum != 2 || deps[1].Minimum != 1 || deps[0].Maximum != 3 || deps[1].Maximum != 2 {
		t.Fatalf("wrong pool split %+v", deps)
	}
	for range 2 {
		if err := d.DeployMachineClasses(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for i, dep := range deps {
		klass := &machine.MachineClass{}
		if err := seed.Get(ctx, client.ObjectKey{Namespace: namespace, Name: dep.ClassName}, klass); err != nil {
			t.Fatal(err)
		}
		var identity struct {
			NetworkUID string `json:"networkUID"`
		}
		if err := json.Unmarshal(klass.ProviderSpec.Raw, &identity); err != nil || identity.NetworkUID != "net-uid" {
			t.Fatal("MachineClass missing observed network UID")
		}
		nt := klass.NodeTemplate
		if nt == nil || nt.Region != "lab" || nt.Zone != w.Spec.Pools[0].Zones[i] || nt.Capacity.Cpu().Value() != 2 || nt.Capacity.Memory().String() != "4Gi" {
			t.Fatalf("wrong template %+v", nt)
		}
		if _, ok := nt.Capacity["gpu"]; !ok {
			t.Fatal("MCM requires gpu even for cpu-only nodes")
		}
		if dep.Labels["custom"] != "label" || dep.Strategy.RollingUpdate.MaxSurge.IntValue() != 1 {
			t.Error("wrong labels or rollout")
		}
		if klass.CredentialsSecretRef.Name != "cloudprovider" || klass.SecretRef.Name != dep.SecretName {
			t.Fatal("incorrect secret wiring")
		}
		secret := &core.Secret{}
		if err := seed.Get(ctx, client.ObjectKey{Namespace: namespace, Name: dep.SecretName}, secret); err != nil {
			t.Fatal(err)
		}
		if len(secret.Data) != 1 || string(secret.Data["userData"]) != "#cloud-config\n# example" || strings.Contains(string(klass.ProviderSpec.Raw), "sensitive") {
			t.Fatal("bootstrap Secret leaked credentials or is missing user data")
		}
		creds := &core.Secret{}
		if err := seed.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "cloudprovider"}, creds); err != nil {
			t.Fatal(err)
		}
		creds.Data["userData"] = secret.Data["userData"]
		central := fake.NewSimpleClientset()
		// The fake tracker omits the Central UID checked by the real driver.
		central.PrependReactor("create", "volumes", func(a ktesting.Action) (bool, runtime.Object, error) {
			disk := a.(ktesting.CreateAction).GetObject().(metav1.Object)
			disk.SetUID(types.UID("uid-" + disk.GetName()))
			return false, nil, nil
		})
		_, err = driver.WithClients(central, func(_ context.Context, namespace, name string) (*evpn.Network, error) {
			return &evpn.Network{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "net-uid"}, Status: evpn.NetworkStatus{VNI: 7, MTU: 1400, Conditions: []metav1.Condition{{Type: evpn.ConditionReady, Status: metav1.ConditionTrue}}}}, nil
		}, registry{}).CreateMachine(ctx, &mcm.CreateMachineRequest{
			Machine: &machine.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", UID: "original-uid"}}, MachineClass: klass, Secret: creds})
		if err != nil {
			t.Fatal(err)
		}
		vm, err := central.ComputeV1alpha1().Machines("tenant").Get(ctx, "worker-1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if vm.Spec.CellSelector.MatchLabels["cell"] != []string{"a", "b"}[i] || vm.Spec.MachineClassRef.Name != "small" || vm.Spec.Interfaces[0].Attachment.Ref.Name != "blue" {
			t.Fatal("wrong placement or attachment")
		}
	}
}

func TestImageRemovedFromProfileCanBeRestoredAndChangesTriggerReplacement(t *testing.T) {
	seed, w, c := fixture(t)
	ctx := t.Context()
	generate := func() string {
		t.Helper()
		d, err := (worker.Factory{Seed: seed}).WorkerDelegate(ctx, w, c)
		if err != nil {
			t.Fatal(err)
		}
		deps, err := d.GenerateMachineDeployments(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = d.UpdateMachineImagesStatus(ctx); err != nil {
			t.Fatal(err)
		}
		if err = seed.Get(ctx, client.ObjectKeyFromObject(w), w); err != nil {
			t.Fatal(err)
		}
		return deps[0].ClassName
	}
	original := generate()
	profile := string(c.CloudProfile.Spec.ProviderConfig.Raw)
	c.CloudProfile.Spec.ProviderConfig.Raw = []byte(strings.Replace(profile, "1.0.0", "2.0.0", 1))
	if got := generate(); got != original {
		t.Error("removing active image should leave classes stable")
	}
	c.CloudProfile.Spec.ProviderConfig.Raw = []byte(strings.Replace(profile, "linux:1.0", "linux:fixed", 1))
	if got := generate(); got == original {
		t.Error("updated disk should roll the pool")
	}
	if w.Status.ProviderStatus == nil || !strings.Contains(string(w.Status.ProviderStatus.Raw), "linux:fixed") || strings.Contains(string(w.Status.ProviderStatus.Raw), "sensitive") {
		t.Fatal("missing or unsafe image status")
	}
}

func TestRejectInvalidPoolsBeforeCreatingAnyClass(t *testing.T) {
	for name, change := range map[string]func(*ext.WorkerPool){
		"unsupported encryption": func(p *ext.WorkerPool) { p.Volume.Encrypted = ptr.To(true) },
		"data volume":            func(p *ext.WorkerPool) { p.DataVolumes = []ext.DataVolume{{Name: "scratch", Size: "5Gi"}} },
		"unknown zone":           func(p *ext.WorkerPool) { p.Zones = []string{"unknown"} },
		"duplicate zone":         func(p *ext.WorkerPool) { p.Zones = []string{"lab-b", "lab-b"} },
		"provider fields":        func(p *ext.WorkerPool) { p.ProviderConfig = &runtime.RawExtension{Raw: []byte("{}")} },
		"in-place":               func(p *ext.WorkerPool) { p.UpdateStrategy = ptr.To(garden.AutoInPlaceUpdate) },
		"unmapped type":          func(p *ext.WorkerPool) { p.MachineType = "other" },
		"missing OS payload":     func(p *ext.WorkerPool) { p.UserDataSecretRef.Key = "missing" },
		"missing image":          func(p *ext.WorkerPool) { p.MachineImage.Version = "0.0.0" },
		"allocation":             func(p *ext.WorkerPool) { p.Maximum = 1 },
		"malformed percentage":   func(p *ext.WorkerPool) { p.MaxSurge = intstr.FromString("invalid") },
	} {
		t.Run(name, func(t *testing.T) {
			seed, w, c := fixture(t)
			bad := w.Spec.Pools[0].DeepCopy()
			bad.Name = "bad"
			change(bad)
			w.Spec.Pools = append(w.Spec.Pools, *bad)
			d, err := (worker.Factory{Seed: seed}).WorkerDelegate(t.Context(), w, c)
			if err == nil {
				err = d.DeployMachineClasses(t.Context())
			}
			if err == nil {
				t.Fatal("expected invalid pool to fail")
			}
			classes := &machine.MachineClassList{}
			if err := seed.List(t.Context(), classes); err != nil || len(classes.Items) != 0 {
				t.Fatal("invalid configuration must not leave partial classes")
			}
		})
	}
}
func TestNetworkAndCredentialIsolation(t *testing.T) {
	for _, key := range []string{"namespace", "userData", "bootstrapPassword", "token", "refNamespace"} {
		t.Run(key, func(t *testing.T) {
			seed, w, c := fixture(t)
			secret := &core.Secret{}
			if err := seed.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: "cloudprovider"}, secret); err != nil {
				t.Fatal(err)
			}
			switch key {
			case "namespace":
				secret.Data[key] = []byte("another-tenant")
			case "refNamespace":
				w.Spec.SecretRef.Namespace = "other"
			case "userData":
				secret.Data[key] = []byte("other payload")
			default:
				delete(secret.Data, key)
			}
			if err := seed.Update(t.Context(), secret); err != nil {
				t.Fatal(err)
			}
			d, err := (worker.Factory{Seed: seed}).WorkerDelegate(t.Context(), w, c)
			if err == nil {
				err = d.DeployMachineClasses(t.Context())
			}
			if err == nil {
				t.Fatal("unsafe credentials allowed")
			}
		})
	}
}
func TestOmittedPoolZonesUseOnlyItsRegion(t *testing.T) {
	seed, w, c := fixture(t)
	w.Spec.Pools[0].Zones = nil
	w.Spec.Pools[0].MaxSurge = intstr.FromInt32(1)
	d, err := (worker.Factory{Seed: seed}).WorkerDelegate(t.Context(), w, c)
	if err != nil {
		t.Fatal(err)
	}
	deps, err := d.GenerateMachineDeployments(t.Context())
	if err != nil || len(deps) != 2 {
		t.Fatalf("expected 2 deployments, got %d: %v", len(deps), err)
	}
	for _, dep := range deps {
		if dep.Strategy.RollingUpdate.MaxSurge.IntValue() == 0 {
			t.Fatal("each zone must be able to roll safely")
		}
	}
}

func TestRestoreImagesFromGardenletState(t *testing.T) {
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
	if err = d.UpdateMachineImagesStatus(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot := workerSnapshot(t, source, w)
	target, fresh, cluster := fixture(t)
	if err := extensions.RestoreExtensionObjectState(ctx, target, snapshot, fresh, "Worker"); err != nil {
		t.Fatal(err)
	}
	var stored core.Secret
	if err := json.Unmarshal(snapshot.Spec.Resources[0].Data.Raw, &stored); err != nil {
		t.Fatal(err)
	}
	forgedImages := strings.Replace(string(stored.Data["images.json"]), "linux:1.0", "attacker:1.0", 1)
	if forgedImages == string(stored.Data["images.json"]) {
		t.Fatal("the fixture has no image reference to alter")
	}
	if err := target.Create(ctx, &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "ectobase-worker-images", Namespace: namespace, Labels: stored.Labels,
	}, Data: map[string]string{"images.json": forgedImages}}); err != nil {
		t.Fatal(err)
	}
	cluster.CloudProfile.Spec.ProviderConfig.Raw = []byte(strings.Replace(string(cluster.CloudProfile.Spec.ProviderConfig.Raw), "1.0.0", "2.0.0", 1))
	restored, err := (worker.Factory{Seed: target}).WorkerDelegate(ctx, fresh, cluster)
	if err != nil {
		t.Fatal(err)
	}
	next, err := restored.GenerateMachineDeployments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if next[0].ClassName != deps[0].ClassName {
		t.Error("restore changed a running disk")
	}
}

func TestDeleteDoesNotRebuildRemovedPools(t *testing.T) {
	ctx := t.Context()
	seed, w, c := fixture(t)
	f := worker.Factory{Seed: seed}
	original, err := f.WorkerDelegate(ctx, w, c)
	if err != nil {
		t.Fatal(err)
	}
	if err = original.DeployMachineClasses(ctx); err != nil {
		t.Fatal(err)
	}
	c.CloudProfile = nil
	w.Spec.Pools[0].UserDataSecretRef.Name = "gone"
	w.Spec.SecretRef.Name = "rotated"
	d, err := f.WorkerDelegate(ctx, w, c)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.PreDeleteHook(ctx); err != nil {
		t.Fatal(err)
	}
	if err = d.DeployMachineClasses(ctx); err != nil {
		t.Fatal(err)
	}
	list := &machine.MachineClassList{}
	if err = seed.List(ctx, list); err != nil || len(list.Items) != 2 {
		t.Fatalf("expected the original two classes: %v", err)
	}
	for _, class := range list.Items {
		if class.CredentialsSecretRef.Name != "rotated" {
			t.Error("original class still points at obsolete credentials")
		}
	}
}

func TestDeleteOfUnprovisionedWorkerNeedsNoCredentialsFinalizer(t *testing.T) {
	seed, w, c := fixture(t)
	a := worker.Actuator{Seed: seed, Reader: seed}
	snapshots := []client.Object{
		&core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ectobase-worker-images", Namespace: namespace, Labels: map[string]string{provider.ClusterLabel: string(c.Shoot.UID)}}},
		&core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ectobase-worker-images", Namespace: namespace, Labels: map[string]string{provider.ClusterLabel: string(c.Shoot.UID)}}},
	}
	for _, snapshot := range snapshots {
		if err := seed.Create(t.Context(), snapshot); err != nil {
			t.Fatal(err)
		}
	}
	c.CloudProfile = nil
	if err := a.Delete(t.Context(), logr.Discard(), w, c); err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range snapshots {
		if err := seed.Get(t.Context(), client.ObjectKeyFromObject(snapshot), snapshot); !apierrors.IsNotFound(err) {
			t.Fatalf("expected snapshot cleanup of %T: %v", snapshot, err)
		}
	}
}

func TestDeleteOfUnprovisionedWorkerRequiresShootIdentity(t *testing.T) {
	seed, w, c := fixture(t)
	c.Shoot = nil
	a := worker.Actuator{Seed: seed, Reader: seed}
	if err := a.Delete(t.Context(), logr.Discard(), w, c); err == nil || !strings.Contains(err.Error(), "missing Shoot identity") {
		t.Fatalf("delete without Shoot identity: %v", err)
	}
}

func TestRejectAmbiguousZoneMapping(t *testing.T) {
	seed, w, c := fixture(t)
	w.Spec.Pools[0].Zones = []string{"lab-a"}
	profile := c.CloudProfile.Spec.ProviderConfig
	profile.Raw = []byte(strings.Replace(string(profile.Raw), "lab-b", "lab-a", 1))
	d, err := (worker.Factory{Seed: seed}).WorkerDelegate(t.Context(), w, c)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.DeployMachineClasses(t.Context()); err == nil {
		t.Fatal("duplicate zone mappings must not depend on profile order")
	}
}

func TestUnavailableZoneTypes(t *testing.T) {
	for _, scenario := range []string{"machine", "volume", "explicit", "none-available"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			seed, w, c := fixture(t)
			w.Spec.Pools[0].Zones = nil
			zones := c.CloudProfile.Spec.Regions[0].Zones
			zones[0].UnavailableMachineTypes = []string{"small"}
			switch scenario {
			case "volume":
				zones[0].UnavailableMachineTypes = nil
				zones[0].UnavailableVolumeTypes = []string{"ceph"}
			case "explicit":
				w.Spec.Pools[0].Zones = []string{"lab-b", "lab-a"}
			case "none-available":
				zones[1].UnavailableVolumeTypes = []string{"ceph"}
			}
			d, err := (worker.Factory{Seed: seed}).WorkerDelegate(ctx, w, c)
			if err != nil {
				t.Fatal(err)
			}
			err = d.DeployMachineClasses(ctx)
			classes := &machine.MachineClassList{}
			if getErr := seed.List(ctx, classes); getErr != nil {
				t.Fatal(getErr)
			}
			if scenario == "explicit" || scenario == "none-available" {
				if err == nil || len(classes.Items) != 0 {
					t.Fatal("deployed an incompatible pool")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			deps, err := d.GenerateMachineDeployments(ctx)
			if err != nil || len(deps) != 1 || deps[0].Minimum != 3 || deps[0].Maximum != 5 || len(classes.Items) != 1 || classes.Items[0].NodeTemplate.Zone != "lab-b" {
				t.Fatalf("expected all replicas in lab-b, got %d deployments and %d classes (%v)", len(deps), len(classes.Items), err)
			}
		})
	}
}

func workerSnapshot(t *testing.T, source client.Client, w *ext.Worker) *garden.ShootState {
	t.Helper()
	ctx := t.Context()
	if len(w.Status.Resources) != 1 || w.Status.State != nil {
		t.Fatal("expected a reference to image metadata without occupying Gardener machine state")
	}
	ref := w.Status.Resources[0].ResourceRef
	if ref.Kind != "Secret" || ref.APIVersion != "v1" {
		t.Fatalf("unexpected resource %+v", ref)
	}
	data := &core.Secret{}
	if err := source.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, data); err != nil {
		t.Fatal(err)
	}
	data.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return &garden.ShootState{Spec: garden.ShootStateSpec{
		Extensions: []garden.ExtensionResourceState{{Kind: "Worker", Name: &w.Name, Resources: w.Status.Resources}},
		Resources:  []garden.ResourceData{{CrossVersionObjectReference: ref, Data: runtime.RawExtension{Raw: raw}}},
	}}
}
