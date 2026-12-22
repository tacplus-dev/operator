// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"fmt"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// checkVolumeID stands in for the PV UID, which exists only after the claim
// binds. No object or Secret name depends on it, so the check renders the
// same objects the install renders. It is never written anywhere.
const checkVolumeID = "00000000-0000-4000-8000-000000000000"

// CheckFreshFleet is the protected pipeline job's read-only pre-run, before
// any write. It sends only GET and LIST requests: no access reviews and no
// dry-run writes. It refuses unless the pinned identities match, the target
// namespace is stopped and holds no claims, controllers or Helm release
// storage, no receipt or marker exists, no admission policy, binding or
// webhook selects the namespace by name, and the render of source passes the
// same collision and gateway-edge checks InstallFreshFleet applies. It
// returns every failure it finds once the identities match, and none quote the document. Besides the
// installer's reads, the job identity needs cluster-wide list on the
// admissionregistration.k8s.io policies, bindings and webhook configurations.
func CheckFreshFleet(ctx context.Context, kube kubernetes.Interface, meta metadata.Interface, reader client.Reader, source []byte, target FreshFleetTarget) error {
	a := target.install()
	a.client = kube
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || kube == nil || meta == nil || reader == nil || !a.validFreshTarget() {
		return errors.New("missing fresh installation check input")
	}
	if err := a.checkTarget(ctx, true); err != nil {
		return err
	}
	failures := append(a.inventory(ctx, meta), a.checkAdmission(ctx), a.checkRender(ctx, reader, source, target.PreservedEdgeUID))
	return errors.Join(failures...)
}

func (a cloudInstall) checkRender(ctx context.Context, reader client.Reader, source []byte, edgeUID types.UID) error {
	uc, kernel, err := a.unboundSource(source)
	if err != nil {
		return err
	}
	r := a.target
	r.volumeUID = checkVolumeID
	doc, err := bindKernel(uc, kernel, r)
	if err != nil {
		return errors.New("cannot bind installation document for the check")
	}
	guard := &freshGuard{ctx: ctx, namespace: r.namespace, edgeUID: edgeUID, reader: reader, check: ctx.Err}
	_, _, err = a.previewFleet(ctx, r, doc, guard)
	return err
}

// checkAdmission refuses an admission policy, policy binding or webhook whose
// namespace selector picks the target namespace by its name, such as one left
// by an earlier installation attempt. A selector that matches every namespace,
// like a provider's cluster-wide webhook, is not specific to this installation.
// Limits: it reads namespace selectors only, not matchConditions or policy
// expressions, and a label other than the namespace name that only this
// namespace carries does not count as naming it.
func (a cloudInstall) checkAdmission(ctx context.Context) error {
	ns, err := a.client.CoreV1().Namespaces().Get(ctx, a.target.namespace, metav1.GetOptions{})
	if err != nil {
		return errors.New("cannot read installation namespace labels")
	}
	var failures []error
	check := func(kind, name string, sel *metav1.LabelSelector) {
		named, err := namesNamespace(sel, ns)
		if err != nil {
			failures = append(failures, fmt.Errorf("cannot evaluate the namespace selector of admission %s %s", kind, name))
		} else if named {
			failures = append(failures, fmt.Errorf("admission %s %s selects namespace %s", kind, name, ns.Name))
		}
	}
	listed := func(kind string, err error) bool {
		if err != nil {
			failures = append(failures, fmt.Errorf("cannot list %s", kind))
		}
		return err == nil
	}
	api := a.client.AdmissionregistrationV1()
	opts := metav1.ListOptions{}
	if l, err := api.ValidatingAdmissionPolicies().List(ctx, opts); listed("ValidatingAdmissionPolicies", err) {
		for _, p := range l.Items {
			check("ValidatingAdmissionPolicy", p.Name, selector(p.Spec.MatchConstraints))
		}
	}
	if l, err := api.ValidatingAdmissionPolicyBindings().List(ctx, opts); listed("ValidatingAdmissionPolicyBindings", err) {
		for _, b := range l.Items {
			check("ValidatingAdmissionPolicyBinding", b.Name, selector(b.Spec.MatchResources))
		}
	}
	if l, err := api.ValidatingWebhookConfigurations().List(ctx, opts); listed("ValidatingWebhookConfigurations", err) {
		for _, c := range l.Items {
			for _, w := range c.Webhooks {
				check("ValidatingWebhookConfiguration", c.Name+"/"+w.Name, w.NamespaceSelector)
			}
		}
	}
	if l, err := api.MutatingWebhookConfigurations().List(ctx, opts); listed("MutatingWebhookConfigurations", err) {
		for _, c := range l.Items {
			for _, w := range c.Webhooks {
				check("MutatingWebhookConfiguration", c.Name+"/"+w.Name, w.NamespaceSelector)
			}
		}
	}
	// Mutating policies may be served only below v1. This check reads v1 alone,
	// so it refuses a server that serves them at another version.
	l, err := api.MutatingAdmissionPolicies().List(ctx, opts)
	if apierrors.IsNotFound(err) {
		failures = append(failures, a.unreadMutatingPolicies())
	} else if listed("MutatingAdmissionPolicies", err) {
		for _, p := range l.Items {
			check("MutatingAdmissionPolicy", p.Name, selector(p.Spec.MatchConstraints))
		}
		if l, err := api.MutatingAdmissionPolicyBindings().List(ctx, opts); listed("MutatingAdmissionPolicyBindings", err) {
			for _, b := range l.Items {
				check("MutatingAdmissionPolicyBinding", b.Name, selector(b.Spec.MatchResources))
			}
		}
	}
	return errors.Join(failures...)
}

func (a cloudInstall) unreadMutatingPolicies() error {
	groups, err := a.client.Discovery().ServerGroups()
	if err != nil {
		return errors.New("cannot discover served admission APIs")
	}
	for _, g := range groups.Groups {
		if g.Name != admissionv1.GroupName {
			continue
		}
		for _, v := range g.Versions {
			resources, err := a.client.Discovery().ServerResourcesForGroupVersion(v.GroupVersion)
			if err != nil {
				return fmt.Errorf("cannot discover %s", v.GroupVersion)
			}
			for _, r := range resources.APIResources {
				if r.Name == "mutatingadmissionpolicies" || r.Name == "mutatingadmissionpolicybindings" {
					return fmt.Errorf("cannot inspect %s served at %s", r.Name, v.GroupVersion)
				}
			}
		}
	}
	return nil
}

func selector(m *admissionv1.MatchResources) *metav1.LabelSelector {
	if m == nil {
		return nil
	}
	return m.NamespaceSelector
}

// namesNamespace reports whether sel selects ns because of its name: it
// matches the namespace's labels but not the same labels under a name no
// namespace can have.
func namesNamespace(sel *metav1.LabelSelector, ns *corev1.Namespace) (bool, error) {
	if sel == nil {
		return false, nil
	}
	s, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil {
		return false, err
	}
	own, other := labels.Set{}, labels.Set{}
	for k, v := range ns.Labels {
		own[k], other[k] = v, v
	}
	own[corev1.LabelMetadataName], other[corev1.LabelMetadataName] = ns.Name, ns.Name+".invalid"
	return s.Matches(own) && !s.Matches(other), nil
}
