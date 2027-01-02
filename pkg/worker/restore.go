// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	garden "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	"github.com/gardener/gardener/pkg/utils/gardener/shootstate"
	machine "github.com/gardener/machine-controller-manager/pkg/apis/machine/v1alpha1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/machine-controller-manager-provider-ectobase/pkg/provider"
)

// Only typed, non-secret class definitions travel in the snapshot Secret.
// The Secret's write permission protects the definitions from ConfigMap-only
// writers. The target seed supplies its own credentials and current pool OS data.
type classDefinition struct {
	Spec     provider.Spec         `json:"spec"`
	Template *machine.NodeTemplate `json:"nodeTemplate"`
}

type binding struct {
	definition classDefinition
	userData   []byte
}

func (d *delegate) readSnapshot(ctx context.Context) (*core.Secret, error) {
	if !slices.Contains(d.worker.Status.Resources, imageResource()) {
		return nil, fmt.Errorf("missing trusted Worker snapshot reference; reconcile the source Worker with this extension and start a fresh target restore attempt")
	}
	snapshot := &core.Secret{}
	if err := d.reader.Get(ctx, d.imageKey(), snapshot); err != nil {
		return nil, err
	}
	if snapshot.Labels[provider.ClusterLabel] != string(d.cluster.Shoot.UID) {
		return nil, fmt.Errorf("Worker snapshot belongs to another Shoot")
	}
	return snapshot, nil
}

// Include classes still present from earlier revisions during a rolling
// update. Rebuilding the map each time drops revisions after Gardener GC.
func (d *delegate) snapshotClasses(ctx context.Context) (string, error) {
	live := &machine.MachineClassList{}
	if err := d.reader.List(ctx, live, client.InNamespace(d.worker.Namespace)); err != nil {
		return "", err
	}
	definitions := map[string]classDefinition{}
	for _, class := range live.Items {
		if class.Provider != provider.Type {
			continue
		}
		var spec provider.Spec
		if err := json.Unmarshal(class.ProviderSpec.Raw, &spec); err != nil {
			return "", fmt.Errorf("invalid MachineClass %s", class.Name)
		}
		if spec.ClusterID == string(d.cluster.Shoot.UID) {
			definitions[class.Name] = classDefinition{Spec: spec, Template: class.NodeTemplate}
		}
	}
	for name, b := range d.plan.classes {
		definitions[name] = b.definition
	}
	raw, err := json.Marshal(definitions)
	return string(raw), err
}

// The generic actuator skips state without a matching deployment and set.
// Refuse to silently abandon live VMs if a pool disappeared during migration.
func (d *delegate) checkRestoredDeployments() error {
	state, err := shootstate.UnmarshalMachineState(d.worker.Status.State.Raw)
	if err != nil {
		return fmt.Errorf("invalid Worker machine state: %w", err)
	}
	for name, dep := range state.MachineDeployments {
		if dep != nil && len(dep.Machines) > 0 && (len(dep.MachineSets) == 0 || !d.plan.deployments.HasDeployment(name)) {
			return fmt.Errorf("no matching deployment and set for live Machines in %q, restore the original worker pool and zones", name)
		}
	}
	return nil
}

// Gardener's RestoreWithoutReconcile attaches machine state to the generated
// deployments before asking the delegate to create classes. The snapshot
// contains the original class names even if the current profile hash changed.
func (d *delegate) classesForDeployment(ctx context.Context) (map[string]binding, error) {
	if last := d.worker.Status.LastOperation; last != nil && last.Type == garden.LastOperationTypeRestore && d.worker.Status.State != nil &&
		slices.Contains(d.worker.Status.Resources, legacyImageResource()) && !slices.Contains(d.worker.Status.Resources, imageResource()) {
		return nil, fmt.Errorf("missing trusted Worker snapshot reference; reconcile the source Worker with this extension and start a fresh target restore attempt")
	}
	result := maps.Clone(d.plan.classes)
	var saved map[string]classDefinition
	for _, dep := range d.plan.deployments {
		if dep.State == nil {
			continue
		}
		needed := sets.New[string]()
		for _, vm := range dep.State.Machines {
			needed.Insert(vm.Spec.Class.Name)
		}
		for _, set := range dep.State.MachineSets {
			if set.Spec.Replicas == 0 {
				continue
			}
			needed.Insert(set.Spec.Template.Spec.Class.Name)
			if set.Spec.MachineClass.Name != "" {
				needed.Insert(set.Spec.MachineClass.Name)
			}
		}
		needed.Delete(dep.ClassName)
		if needed.Len() == 0 {
			continue
		}
		if saved == nil {
			snapshot, err := d.readSnapshot(ctx)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(snapshot.Data["classes.json"], &saved); err != nil {
				return nil, fmt.Errorf("invalid Worker class snapshot")
			}
		}
		current := d.plan.classes[dep.ClassName]
		for name := range needed {
			previous, ok := saved[name]
			if !ok || !strings.HasPrefix(name, dep.Name+"-") || !previous.compatible(current.definition.Spec) {
				return nil, fmt.Errorf("missing or incompatible MachineClass %q for restored deployment %s", name, dep.Name)
			}
			result[name] = binding{definition: previous, userData: current.userData}
		}
	}
	return result, nil
}

func (c classDefinition) compatible(current provider.Spec) bool {
	s := c.Spec
	return s.Validate() == nil && len(s.CellSelector) > 0 && s.ClusterID == current.ClusterID &&
		s.Network == current.Network && s.NetworkUID == current.NetworkUID && s.NetworkClass == current.NetworkClass &&
		c.Template != nil && c.Template.Zone == s.Zone && c.Template.Region == s.Region && c.Template.InstanceType == s.MachineClass
}
