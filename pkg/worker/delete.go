// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"fmt"

	"github.com/gardener/gardener/extensions/pkg/controller"
	"github.com/gardener/gardener/extensions/pkg/controller/worker"
	constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	ext "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	machine "github.com/gardener/machine-controller-manager/pkg/apis/machine/v1alpha1"
	"github.com/go-logr/logr"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/machine-controller-manager-provider-ectobase/pkg/provider"
)

// Actuator handles a failed first reconciliation before handing normal
// MachineDeployment teardown to Gardener.
type Actuator struct {
	worker.Actuator
	Seed   client.Client
	Reader client.Reader
}

func (a Actuator) Delete(ctx context.Context, log logr.Logger, w *ext.Worker, c *controller.Cluster) error {
	ns := client.InNamespace(w.Namespace)
	classes := &machine.MachineClassList{}
	if err := a.Reader.List(ctx, classes, ns); err != nil {
		return err
	}
	if len(classes.Items) > 0 {
		return a.Actuator.Delete(ctx, log, w, c)
	}
	// No class exists for MCM to acquire the credential Secret. Check the API
	// directly so informer lag cannot make us mistake a live pool for this case.
	for _, list := range []client.ObjectList{&machine.MachineList{}, &machine.MachineSetList{}, &machine.MachineDeploymentList{}} {
		if err := a.Reader.List(ctx, list, ns, client.Limit(1)); err != nil {
			return err
		}
		if meta.LenList(list) > 0 {
			return fmt.Errorf("waiting for remaining machine resources without a class")
		}
	}
	if c.Shoot == nil || c.Shoot.UID == "" {
		return fmt.Errorf("missing Shoot identity")
	}
	if err := a.Seed.DeleteAllOf(ctx, &core.Secret{}, ns, client.MatchingLabels{provider.ClusterLabel: string(c.Shoot.UID), constants.GardenerPurpose: constants.GardenPurposeMachineClass}); err != nil {
		return err
	}
	return removeImages(ctx, a.Seed, w, c)
}

func (d *delegate) PreDeleteHook(context.Context) error { d.deleting = true; return nil }
func (d *delegate) PostDeleteHook(ctx context.Context) error {
	return removeImages(ctx, d.seed, d.worker, d.cluster)
}

func removeImages(ctx context.Context, seed client.Client, w *ext.Worker, c *controller.Cluster) error {
	if c.Shoot == nil || c.Shoot.UID == "" {
		return fmt.Errorf("missing Shoot identity")
	}
	for _, obj := range []client.Object{&core.Secret{}, &core.ConfigMap{}} {
		if err := seed.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: imageMap}, obj); err != nil {
			if err := client.IgnoreNotFound(err); err != nil {
				return err
			}
			continue
		}
		if obj.GetLabels()[provider.ClusterLabel] != string(c.Shoot.UID) {
			continue
		}
		uid, version := obj.GetUID(), obj.GetResourceVersion()
		if err := client.IgnoreNotFound(seed.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &version})); err != nil {
			return err
		}
	}
	return nil
}

// The generic actuator redeploys classes before deletion to refresh the
// credentials. Existing classes need no new image resolution or OS payload.
func (d *delegate) refreshCredentials(ctx context.Context) error {
	ref := d.worker.Spec.SecretRef
	if ref.Namespace != d.worker.Namespace || ref.Name == "" {
		return fmt.Errorf("invalid credentials reference")
	}
	list := &machine.MachineClassList{}
	if err := d.seed.List(ctx, list, client.InNamespace(d.worker.Namespace)); err != nil {
		return err
	}
	for _, class := range list.Items {
		if class.Provider != provider.Type {
			return fmt.Errorf("foreign MachineClass %s", class.Name)
		}
		if class.CredentialsSecretRef != nil && *class.CredentialsSecretRef == ref {
			continue
		}
		patch := client.MergeFromWithOptions(class.DeepCopy(), client.MergeFromWithOptimisticLock{})
		class.CredentialsSecretRef = &ref
		if err := d.seed.Patch(ctx, &class, patch); err != nil {
			return err
		}
	}
	return nil
}
