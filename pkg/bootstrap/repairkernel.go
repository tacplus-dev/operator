// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"strconv"

	"github.com/spf13/cobra"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	"go.uber.org/zap"
	"helm.sh/helm/v3/pkg/action"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Leave unregistered until the owner provides a serialized release, scoped
// clients and independent installation, volume and image approval checks.
func newKernelRepairCommand(cfg *action.Configuration, kube client.Client, log *zap.Logger,
	namespace string, verify func(context.Context, string, int, string, string) error) *cobra.Command {
	return &cobra.Command{
		Use:   "repair-kernel <helm-revision> <current-image> <approved-image>",
		Short: "Correct only the Kernel image of a fresh fleet installation",
		Args:  cobra.ExactArgs(3),
		// The root normally expands --uni-config before running a command.
		// Repair takes its inputs only from the owner and installed release.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("uni-config") || cmd.Flags().Changed("dir") || cmd.Flags().Changed("home") {
				return errors.New("repair does not accept config or home flags")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			version, err := strconv.Atoi(args[0])
			if err != nil || version < 1 || strconv.Itoa(version) != args[0] {
				return errors.New("expected a positive Helm revision")
			}
			if verify == nil {
				return errors.New("missing installation and image verifier")
			}
			ctx := cmd.Context()
			old, next := args[1], args[2]
			return reconciler.RepairKernelImage(ctx, cfg, kube, log, namespace, version, old, next, func() error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := verify(ctx, namespace, version, old, next); err != nil {
					return err
				}
				return ctx.Err()
			})
		},
	}
}
