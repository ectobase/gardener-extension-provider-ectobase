// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	garden "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	ext "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	osc "github.com/gardener/gardener/pkg/component/extensions/operatingsystemconfig"
	gardenworker "github.com/gardener/gardener/pkg/component/extensions/worker"
	machine "github.com/gardener/machine-controller-manager/pkg/apis/machine/v1alpha1"
	"github.com/go-logr/logr"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"
)

func exampleCluster(t *testing.T) (*garden.Shoot, *garden.CloudProfile) {
	t.Helper()
	var shoot garden.Shoot
	var profile garden.CloudProfile
	for file, obj := range map[string]any{"shoot": &shoot, "cloudprofile": &profile} {
		data, err := os.ReadFile("../../example/" + file + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.UnmarshalStrict(data, obj); err != nil {
			t.Fatal(err)
		}
	}
	shoot.Name = "test"
	shoot.UID = "shoot-a"
	shoot.Status.TechnicalID = shootNS
	// Hibernation lets the real Gardener actuator converge with zero live Nodes.
	shoot.Spec.Hibernation = &garden.Hibernation{Enabled: new(true)}
	return &shoot, &profile
}

func clusterResource(t *testing.T, shoot *garden.Shoot, profile *garden.CloudProfile) *ext.Cluster {
	t.Helper()
	raw := func(obj any) runtime.RawExtension {
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: b}
	}
	return &ext.Cluster{ObjectMeta: metav1.ObjectMeta{Name: shoot.Status.TechnicalID}, Spec: ext.ClusterSpec{Shoot: raw(shoot), CloudProfile: raw(profile)}}
}

func testWorker(t *testing.T, c client.Client, restricted *rest.Config, shoot *garden.Shoot, profile *garden.CloudProfile, infra *ext.Infrastructure) {
	t.Helper()
	ctx := t.Context()
	component, secret := newWorker(t, c, shoot, profile, infra, []byte("#cloud-config\n# <<MACHINE_NAME>>"))
	must(t, component.Deploy(ctx))
	w := &ext.Worker{}
	if err := wait.PollUntilContextTimeout(ctx, 150*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKey{Namespace: shootNS, Name: shoot.Name}, w); err != nil {
			return false, err
		}
		return w.Status.LastOperation != nil && w.Status.LastOperation.State == garden.LastOperationStateSucceeded, nil
	}); err != nil {
		t.Fatalf("Worker failed: %v, operation %+v, error %+v", err, w.Status.LastOperation, w.Status.LastError)
	}
	if len(w.Status.MachineDeployments) != 1 || len(w.Status.Resources) != 1 || w.Status.Resources[0].ResourceRef.Kind != "Secret" || w.Status.ProviderStatus == nil {
		t.Fatal("missing worker deployment or migration state")
	}
	deployment := &machine.MachineDeployment{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: shootNS, Name: w.Status.MachineDeployments[0].Name}, deployment); err != nil {
		t.Fatal(err)
	}
	class, data := checkClass(t, c, deployment.Spec.Template.Spec.Class.Name, secret, infra.Spec.SecretRef)
	mcm := &apps.Deployment{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: shootNS, Name: "machine-controller-manager"}, mcm); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas != 0 || mcm.Spec.Replicas == nil || *mcm.Spec.Replicas != 0 {
		t.Fatal("workers or MCM still active during hibernation")
	}

	// Stand in for MCM's credential acquisition and release on a seed
	// with no MCM process. Delete the OS source before the Worker.
	credentials := &core.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: shootNS, Name: class.CredentialsSecretRef.Name}, credentials); err != nil {
		t.Fatal(err)
	}
	t.Run("migration", func(t *testing.T) {
		testMigration(t, c, restricted, shoot, profile, w, deployment, credentials)
	})
	const finalizer = "machine.sapcloud.io/machine-controller"
	controllerutil.AddFinalizer(credentials, finalizer)
	if err := c.Update(ctx, credentials); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if err := component.Destroy(ctx); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 150*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
		err := c.Get(ctx, client.ObjectKeyFromObject(class), &machine.MachineClass{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}); err != nil {
		t.Fatalf("class deletion stalled: %v", err)
	}
	controllerutil.RemoveFinalizer(credentials, finalizer)
	if err := c.Update(ctx, credentials); err != nil {
		t.Fatal(err)
	}
	if err := component.WaitCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	images := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ectobase-worker-images", Namespace: shootNS}}
	legacy := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ectobase-worker-images", Namespace: shootNS}}
	for _, obj := range []client.Object{deployment, data, images, legacy} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("expected removal of %T: %v", obj, err)
		}
	}
}

func newWorker(t *testing.T, c client.Client, shoot *garden.Shoot, profile *garden.CloudProfile, infra *ext.Infrastructure, data []byte) (gardenworker.Interface, *core.Secret) {
	t.Helper()
	ctx := t.Context()
	secret := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "os-data", Namespace: shootNS}, Data: map[string][]byte{ext.OperatingSystemConfigSecretDataKey: data}}
	if err := c.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	component := gardenworker.New(logr.Discard(), c, &gardenworker.Values{
		Name: shoot.Name, Namespace: shootNS, Type: shoot.Spec.Provider.Type, Region: shoot.Spec.Region,
		Workers: shoot.Spec.Provider.Workers, MachineTypes: profile.Spec.MachineTypes, InfrastructureProviderStatus: infra.Status.ProviderStatus,
		KubernetesVersion: semver.MustParse(shoot.Spec.Kubernetes.Version),
		WorkerPoolNameToOperatingSystemConfigsMap: map[string]*osc.OperatingSystemConfigs{
			"cpu": {Init: osc.Data{SecretName: &secret.Name, GardenerNodeAgentSecretName: "agent-cpu"}},
		},
	}, 250*time.Millisecond, time.Second, 2*time.Minute)
	return component, secret
}

func checkClass(t *testing.T, c client.Client, name string, source *core.Secret, credentials core.SecretReference) (*machine.MachineClass, *core.Secret) {
	t.Helper()
	ctx := t.Context()
	class := &machine.MachineClass{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: shootNS, Name: name}, class); err != nil {
		t.Fatal(err)
	}
	if class.Provider != "ectobase" || class.SecretRef == nil || class.CredentialsSecretRef == nil || *class.CredentialsSecretRef != credentials ||
		class.SecretRef.Namespace != shootNS || class.SecretRef.Name == credentials.Name {
		t.Fatal("wrong class or secret references")
	}
	data := &core.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: shootNS, Name: class.SecretRef.Name}, data); err != nil {
		t.Fatal(err)
	}
	if len(data.Data) != 1 || len(data.Data["userData"]) == 0 || !bytes.Equal(data.Data["userData"], source.Data[ext.OperatingSystemConfigSecretDataKey]) {
		t.Fatal("init data lost or mixed with credentials")
	}
	return class, data
}
