package reconciler

import (
	"context"
	"fmt"

	"helm.sh/helm/v3/pkg/releaseutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func deploymentReady(d *appsv1.Deployment, count int32) bool {
	s := d.Status
	return d.Generation > 0 && d.DeletionTimestamp == nil && d.Spec.Replicas != nil && *d.Spec.Replicas == count &&
		s.ObservedGeneration == d.Generation && s.Replicas == count && s.UpdatedReplicas == count &&
		s.ReadyReplicas == count && s.AvailableReplicas == count
}

// A Helm revision records intent. Check the workloads in that render against
// the API server, including tenant namespaces outside the manager's cache.
func (r *Reconciler) checkRevision(ctx context.Context, ns, manifest string) error {
	reader := r.apiReader
	if reader == nil {
		reader = r.client
	}
	docs := releaseutil.SplitManifests(manifest)
	for _, key := range sortedKeys(docs) {
		var want struct {
			Kind     string
			Metadata struct{ Name, Namespace string }
			Spec     struct {
				Replicas *int32
				Template corev1.PodTemplateSpec
			}
		}
		if err := k8syaml.Unmarshal([]byte(docs[key]), &want); err != nil {
			return fmt.Errorf("invalid release manifest at %s", key)
		}
		name := client.ObjectKey{Name: want.Metadata.Name, Namespace: want.Metadata.Namespace}
		if name.Namespace == "" {
			name.Namespace = ns
		}
		count := int32(1)
		if want.Spec.Replicas != nil {
			count = *want.Spec.Replicas
		}
		var obj client.Object
		var tmpl corev1.PodTemplateSpec
		var ready bool
		switch want.Kind {
		case "Deployment":
			var d appsv1.Deployment
			if err := reader.Get(ctx, name, &d); err != nil {
				return fmt.Errorf("reading deployment %s: %w", name, err)
			}
			ready = deploymentReady(&d, count)
			obj, tmpl = &d, d.Spec.Template
		case "StatefulSet":
			var st appsv1.StatefulSet
			if err := reader.Get(ctx, name, &st); err != nil {
				return fmt.Errorf("reading statefulset %s: %w", name, err)
			}
			s := st.Status
			ready = st.Spec.Replicas != nil && *st.Spec.Replicas == count &&
				s.ObservedGeneration == st.Generation && s.Replicas == count && s.UpdatedReplicas == count &&
				s.ReadyReplicas == count && s.AvailableReplicas == count &&
				(count == 0 || (s.UpdateRevision != "" && s.CurrentRevision == s.UpdateRevision))
			obj, tmpl = &st, st.Spec.Template
		default:
			continue
		}
		owner := obj.GetAnnotations()
		if !ready || obj.GetGeneration() <= 0 || obj.GetDeletionTimestamp() != nil || owner[helmReleaseNameAnnotation] != releaseName || owner[helmReleaseNamespaceAnnotation] != ns || !matchesRevision(want.Spec.Template, tmpl) {
			return fmt.Errorf("%s %s has not reached the ready target revision", want.Kind, name)
		}
	}
	return nil
}

// Compare the chart's release identifiers, not the entire PodSpec. The API
// server fills omitted numeric fields such as probe success thresholds.
func matchesRevision(want, live corev1.PodTemplateSpec) bool {
	if !apiequality.Semantic.DeepDerivative(want.Labels, live.Labels) ||
		!apiequality.Semantic.DeepDerivative(want.Annotations, live.Annotations) {
		return false
	}
	imagesMatch := func(target, current []corev1.Container) bool {
		if len(target) != len(current) {
			return false
		}
		for i, c := range target {
			if c.Name != current[i].Name || c.Image != current[i].Image {
				return false
			}
		}
		return true
	}
	return imagesMatch(want.Spec.Containers, live.Spec.Containers) &&
		imagesMatch(want.Spec.InitContainers, live.Spec.InitContainers)
}
