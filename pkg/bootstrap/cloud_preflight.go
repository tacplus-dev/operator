// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/clientcmd"
)

// preflight checks prerequisites for a fresh run. The authorization reviews
// ask about the job's own rights and never persist resources. This snapshot
// cannot authorize installation or replace continuous fencing.
func (a cloudInstall) preflight(ctx context.Context, meta metadata.Interface) error {
	if a.client == nil || !a.validTarget() || meta == nil {
		return errors.New("missing or conflicting installation target")
	}
	if err := a.checkTarget(ctx, true); err != nil {
		return err
	}
	ns := a.target.namespace
	failures := a.inventory(ctx, meta)
	// The reads above exercise namespaced inventory, marker, class and driver
	// access. Query the remaining rights without creating a trial workload.
	check := func(scope, group, resource, name, sub string, verbs ...string) {
		for _, verb := range verbs {
			req := &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authv1.ResourceAttributes{Namespace: scope, Group: group, Version: "v1", Resource: resource, Verb: verb, Name: name, Subresource: sub}}}
			review, err := a.client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, req, metav1.CreateOptions{})
			if err != nil || !review.Status.Allowed || review.Status.Denied || review.Status.EvaluationError != "" {
				target := resource
				if sub != "" {
					target += "/" + sub
				}
				if scope == a.owner {
					target = "owner " + target
				}
				failures = append(failures, fmt.Errorf("unconfirmed installer permission: %s %s", verb, target))
			}
		}
	}
	check("", "", "persistentvolumes", "", "", "get")
	check("", "", "nodes", "", "", "list")
	check("", "storage.k8s.io", "volumeattachments", "", "", "list")
	check(ns, "", "persistentvolumeclaims", "", "", "create")
	check(ns, "", "persistentvolumeclaims", "data-kernel-0", "", "get")
	check(ns, "", "configmaps", "", "", "create")
	check(ns, "", "configmaps", "kernel-installation", "", "update")
	check(a.owner, "", "configmaps", "", "", "create")
	check(ns, "", "pods", "", "", "create", "get", "delete")
	check(ns, "", "pods", "", "log", "get")
	check(ns, "", "secrets", "", "", "create", "get", "delete")
	return errors.Join(failures...)
}

// inventory only reads: no workloads, claims, receipt, marker or Helm
// release storage may exist in the target namespace.
func (a cloudInstall) inventory(ctx context.Context, meta metadata.Interface) []error {
	return append([]error{a.checkFresh(ctx)}, a.writerInventory(ctx, meta, true)...)
}

func (a cloudInstall) writerInventory(ctx context.Context, meta metadata.Interface, requireNoClaims bool) []error {
	failures := []error{a.checkStopped(ctx)}
	// A scaled-to-zero controller can start again. A Helm release also survives
	// deletion of all its pods. Query metadata only in the target namespace.
	for _, group := range []struct {
		group     string
		resources []string
	}{
		{"", []string{"persistentvolumeclaims", "replicationcontrollers", "secrets", "configmaps"}},
		{"apps", []string{"deployments", "statefulsets", "replicasets", "daemonsets"}},
		{"batch", []string{"jobs", "cronjobs"}},
	} {
		for _, resource := range group.resources {
			if resource == "persistentvolumeclaims" && !requireNoClaims {
				continue
			}
			opts := metav1.ListOptions{Limit: 1}
			description := resource
			if resource == "secrets" || resource == "configmaps" {
				opts.LabelSelector = "owner=helm"
				description = "Helm " + resource
			}
			found, err := meta.Resource(schema.GroupVersionResource{Group: group.group, Version: "v1", Resource: resource}).Namespace(a.target.namespace).List(ctx, opts)
			if err != nil || len(found.Items) != 0 || found.Continue != "" {
				failures = append(failures, fmt.Errorf("cannot confirm absence of %s", description))
			}
		}
	}
	return failures
}

func init() {
	rootCmd.AddCommand(newInstallPreflight())
}

func newInstallPreflight() *cobra.Command {
	var a cloudInstall
	var file string
	cmd := &cobra.Command{
		Use:          "install-preflight",
		Short:        "Check installer permissions, target identity and prior workloads without changing cluster state",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			for _, flag := range []string{"dir", "home", "uni-config"} {
				if cmd.Flags().Changed(flag) {
					return errors.New("preflight does not accept config or home flags")
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			// No implicit HOME, ambient context or in-cluster credentials.
			if file == "" {
				return errors.New("explicit protected kubeconfig required")
			}
			raw, err := clientcmd.LoadFromFile(file)
			if err != nil || raw.CurrentContext == "" {
				return errors.New("invalid protected kubeconfig")
			}
			cfg, err := clientcmd.NewNonInteractiveClientConfig(*raw, raw.CurrentContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
			if err != nil {
				return errors.New("invalid protected context")
			}
			a.client, err = kubernetes.NewForConfig(cfg)
			if err != nil {
				return errors.New("cannot initialize Kubernetes client")
			}
			meta, err := metadata.NewForConfig(cfg)
			if err != nil {
				return errors.New("cannot initialize metadata client")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			if err := a.preflight(ctx, meta); err != nil {
				return err
			}
			cmd.Println("Prerequisite checks passed. Continuous exclusion and installation authorization remain separate.")
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&file, "kubeconfig", "", "Protected job kubeconfig file")
	f.StringVar(&a.clusterUID, "cluster-uid", "", "Expected kube-system namespace UID")
	f.StringVar(&a.target.namespace, "namespace", "", "Fresh deployment namespace")
	f.StringVar(&a.target.namespaceUID, "namespace-uid", "", "Expected deployment namespace UID")
	f.StringVar(&a.owner, "owner-namespace", "", "Protected receipt namespace")
	f.StringVar(&a.ownerUID, "owner-namespace-uid", "", "Expected receipt namespace UID")
	f.StringVar(&a.class, "storage-class", "", "Delayed-binding storage class")
	f.StringVar(&a.classUID, "storage-class-uid", "", "Expected storage class UID")
	f.StringVar(&a.target.driver, "driver", "", "Approved CSI driver")
	f.StringVar(&a.driverUID, "driver-uid", "", "Expected CSI driver UID")
	return cmd
}
