// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"fmt"
	"slices"

	"github.com/gardener/gardener/extensions/pkg/controller/worker"
	garden "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	ext "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	autoscaling "k8s.io/api/autoscaling/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/ectobase/gardener-extension-provider-ectobase/pkg/apis"
	"github.com/ectobase/machine-controller-manager-provider-ectobase/pkg/provider"
)

const imageMap = "ectobase-worker-images"

func (d *delegate) imageKey() client.ObjectKey {
	return client.ObjectKey{Namespace: d.worker.Namespace, Name: imageMap}
}

func imageResource() garden.NamedResourceReference {
	return garden.NamedResourceReference{Name: imageMap, ResourceRef: autoscaling.CrossVersionObjectReference{APIVersion: "v1", Kind: "Secret", Name: imageMap}}
}

func legacyImageResource() garden.NamedResourceReference {
	return garden.NamedResourceReference{Name: imageMap, ResourceRef: autoscaling.CrossVersionObjectReference{APIVersion: "v1", Kind: "ConfigMap", Name: imageMap}}
}

func (d *delegate) resolveImage(ctx context.Context, images []apis.Image, requested ext.MachineImage, arch string) (apis.Image, error) {
	matches := func(img apis.Image) bool {
		return img.Name == requested.Name && img.Version == requested.Version && img.Architecture == arch
	}
	if i := slices.IndexFunc(images, matches); i >= 0 {
		if slices.ContainsFunc(images[i+1:], matches) {
			return apis.Image{}, fmt.Errorf("ambiguous disk image mapping for %s", requested.Name)
		}
		return images[i], nil
	}
	raw := d.worker.Status.ProviderStatus
	if raw == nil && slices.Contains(d.worker.Status.Resources, imageResource()) {
		snapshot, err := d.readSnapshot(ctx)
		if err != nil {
			return apis.Image{}, err
		}
		raw = &runtime.RawExtension{Raw: snapshot.Data["images.json"]}
	}
	if raw != nil {
		var status apis.WorkerStatus
		if err := apis.Decode(raw, "WorkerStatus", &status); err != nil {
			return apis.Image{}, err
		}
		if i := slices.IndexFunc(status.Images, matches); i >= 0 {
			return status.Images[i], nil
		}
	}
	return apis.Image{}, worker.ErrorMachineImageNotFound(requested.Name, requested.Version, arch)
}

func (d *delegate) UpdateMachineImagesStatus(ctx context.Context) error {
	if err := d.prepare(ctx); err != nil {
		return err
	}
	raw, err := apis.Encode(apis.WorkerStatus{TypeMeta: metav1.TypeMeta{APIVersion: apis.Version, Kind: "WorkerStatus"}, Images: d.plan.images})
	if err != nil {
		return err
	}
	// Gardener reserves Worker.status.state for its machine snapshot.
	classes, err := d.snapshotClasses(ctx)
	if err != nil {
		return err
	}
	key := d.imageKey()
	snapshot := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	if _, err := controllerutil.CreateOrPatch(ctx, d.seed, snapshot, func() error {
		id := string(d.cluster.Shoot.UID)
		if snapshot.ResourceVersion != "" && snapshot.Labels[provider.ClusterLabel] != id {
			return fmt.Errorf("foreign image mapping %s", key.Name)
		}
		metav1.SetMetaDataLabel(&snapshot.ObjectMeta, provider.ClusterLabel, id)
		snapshot.Type = core.SecretTypeOpaque
		snapshot.Data = map[string][]byte{"images.json": raw.Raw, "classes.json": []byte(classes)}
		return nil
	}); err != nil {
		return err
	}
	patch := client.MergeFrom(d.worker.DeepCopy())
	d.worker.Status.Resources = slices.DeleteFunc(d.worker.Status.Resources, func(r garden.NamedResourceReference) bool {
		return r == imageResource() || r == legacyImageResource()
	})
	d.worker.Status.Resources = append(d.worker.Status.Resources, imageResource())
	d.worker.Status.ProviderStatus = raw
	return d.seed.Status().Patch(ctx, d.worker, patch)
}
