// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/reflect/protoreflect"

	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

// uniConfigSource is --uni-config: the uni-config the command runs from, a
// file or "-" for stdin. Set, it is the operator's only input: it is expanded
// into the config directory (--dir, which must be empty, or a private
// temporary one) before the command runs.
var uniConfigSource string
var loadedUniConfig []byte

// homeDir is --home: where the process and the helm SDK keep what they keep
// under a home (HOME, HELM_CACHE_HOME, HELM_CONFIG_HOME, HELM_DATA_HOME), for a
// pod whose root filesystem is read-only. A flag the operator chart passes, not
// environment it sets: a pod's env carries nothing the uni-config does not say
// (#17).
var homeDir string

var (
	validateRecord bool
	showRedacted   bool
)

func init() {
	rootCmd.PersistentFlags().StringVar(&uniConfigSource, "uni-config", "", "run from this uni-config (a file, or - for stdin) instead of a config directory")
	rootCmd.PersistentFlags().StringVar(&homeDir, "home", "", "keep the process's and the helm SDK's home directories under this directory")
	rootCmd.PersistentPreRunE = expandUniConfigFlag

	rootCmd.AddCommand(validateCmd)
	validateCmd.Flags().BoolVar(&validateRecord, "record", false, "validate a record (uni-config record): secret versions, no secret values")
	rootCmd.AddCommand(uniConfigCmd)
	uniConfigCmd.AddCommand(uniConfigAssembleCmd)
	uniConfigCmd.AddCommand(uniConfigRecordCmd)
	uniConfigCmd.AddCommand(uniConfigDigestCmd)
	uniConfigCmd.AddCommand(uniConfigShowCmd)
	uniConfigShowCmd.Flags().BoolVar(&showRedacted, "redacted", false, "show the redacted view (required: it is the only view)")
	uniConfigAssembleCmd.Flags().StringVar(&assembleCryptoEnv, "crypto-from-env", "", "read crypto.yaml's content from this environment variable instead of the config dir")
	uniConfigAssembleCmd.Flags().StringArrayVar(&assembleSecretEnv, "secret-from-env", nil, "set a secrets field from an environment variable, as <field>=<VARIABLE>, e.g. oauth_apple_signin_key_p8=FLEET_APPLE_KEY_P8 (repeatable)")
}

// setHome points HOME and the helm SDK's homes under dir.
func setHome(dir string) error {
	for name, sub := range map[string]string{
		"HOME":             "",
		"HELM_CACHE_HOME":  "helm/cache",
		"HELM_CONFIG_HOME": "helm/config",
		"HELM_DATA_HOME":   "helm/data",
	} {
		if err := os.Setenv(name, filepath.Join(dir, sub)); err != nil {
			return err
		}
	}
	return nil
}

var temporaryUniConfigDir string

// expandUniConfigFlag expands --uni-config, when set, into the config
// directory every command reads.
func expandUniConfigFlag(cmd *cobra.Command, args []string) error {
	if homeDir != "" {
		if err := setHome(homeDir); err != nil {
			return err
		}
	}
	if uniConfigSource == "" {
		return nil
	}
	data, err := readUniConfigSource(uniConfigSource, cmd.InOrStdin())
	if err != nil {
		return fmt.Errorf("reading the uni-config: %w", err)
	}
	uc, err := ParseUniConfig(data)
	if err != nil {
		return err
	}
	dir := configDir
	if dir == "" {
		tmp, err := os.MkdirTemp("", "uni-config-")
		if err != nil {
			return err
		}
		temporaryUniConfigDir = tmp
		dir = tmp
	}
	if err := ExpandUniConfig(uc, dir); err != nil {
		return err
	}
	configDir = dir
	loadedUniConfig = data
	return nil
}

var validateCmd = &cobra.Command{
	Use:   "validate <uni-config|->",
	Short: "Validate a uni-config before it is applied",
	Long: `Validate a uni-config: the document the deployment's pipeline assembles and
applies as the uni-config Secret. Run by the pipeline's diff stage before apply.

It refuses a tenant-scoped key (a tenant's configuration is its own
uni-config's), an unknown or retired field (naming its path), a missing
required secret or secret version (naming it), a secret version that is not
immutable, secret material outside secrets, a deployment that does not build
(each service's config is checked against that service's Config), and an image
not pinned by digest. Nothing is printed of the document itself.

With --record it checks a record (uni-config record) instead: secret versions,
and no secret value.

Examples:
  schematic-operator validate uni-config.yaml
  schematic-operator uni-config assemble ... | schematic-operator validate -
  schematic-operator validate --record candidate.yaml`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		data, err := readUniConfigSource(args[0], cmd.InOrStdin())
		if err != nil {
			return fmt.Errorf("reading the uni-config: %w", err)
		}
		validate := ValidateUniConfig
		if validateRecord {
			validate = ValidateUniConfigRecord
		}
		if err := validate(data); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "uni-config: valid")
		return nil
	},
}

var uniConfigCmd = &cobra.Command{
	Use:   "uni-config",
	Short: "Work with the uni-config, the one document that defines a deployment",
}

var (
	assembleCryptoEnv string
	assembleSecretEnv []string
)

var uniConfigAssembleCmd = &cobra.Command{
	Use:   "assemble",
	Short: "Assemble a uni-config from a config dir and the job's secret variables",
	Long: `Assemble the uni-config from the config directory (operator.yaml, images.yaml,
services/, secret-versions.yaml and, if present, crypto.yaml) and write it to
stdout as YAML. secret-versions.yaml names the immutable version of each secret;
their values come from the job's environment, which fetched those versions, so
a pipeline assembles the document in memory and pipes it on:

  schematic-operator uni-config assemble \
      --crypto-from-env FLEET_CRYPTO_YAML \
      --secret-from-env oauth_apple_signin_key_p8=FLEET_APPLE_KEY_P8 |
    schematic-operator validate -

The output holds every secret of the deployment: pipe it, never save or print
it. What a pipeline keeps is its record (uni-config record) and digest.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		uc, err := AssembleUniConfig(resolveConfigDir())
		if err != nil {
			return err
		}
		if err := assembleSecretsFromEnv(uc, assembleCryptoEnv, assembleSecretEnv, os.LookupEnv); err != nil {
			return err
		}
		data, err := protoOperatorV1.UniConfigToYAML(uc)
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(data)
		return err
	},
}

// assembleSecretsFromEnv sets uc's secrets from the named environment
// variables: crypto.yaml's content from cryptoEnv, and each
// "<field>=<VARIABLE>" of fields into secrets. An unset variable, or a field
// Secrets does not declare, is refused by name.
func assembleSecretsFromEnv(uc *protoOperatorV1.UniConfig, cryptoEnv string, fields []string, lookup func(string) (string, bool)) error {
	if uc.Secrets == nil {
		uc.Secrets = &protoOperatorV1.Secrets{}
	}
	if cryptoEnv != "" {
		fields = append([]string{"crypto=" + cryptoEnv}, fields...)
	}
	m := uc.Secrets.ProtoReflect()
	for _, f := range fields {
		field, variable, ok := strings.Cut(f, "=")
		if !ok || field == "" || variable == "" {
			return fmt.Errorf("--secret-from-env %q: want <field>=<VARIABLE>", f)
		}
		fd := m.Descriptor().Fields().ByName(protoreflect.Name(field))
		if fd == nil || fd.Kind() != protoreflect.StringKind {
			return fmt.Errorf("--secret-from-env: secrets.%s is not a field of secrets", field)
		}
		value, set := lookup(variable)
		if !set {
			return fmt.Errorf("--secret-from-env secrets.%s: %s is not set", field, variable)
		}
		m.Set(fd, protoreflect.ValueOfString(value))
	}
	return nil
}

// readUniConfigArg reads and parses the uni-config a command names: a record
// or an applied document, which hold the same non-secret part.
func readUniConfigArg(cmd *cobra.Command, src string) (*protoOperatorV1.UniConfig, error) {
	data, err := readUniConfigSource(src, cmd.InOrStdin())
	if err != nil {
		return nil, fmt.Errorf("reading the uni-config: %w", err)
	}
	if uc, err := ParseUniConfigRecord(data); err == nil {
		return uc, nil
	}
	return ParseUniConfig(data)
}

var uniConfigRecordCmd = &cobra.Command{
	Use:   "record <uni-config|->",
	Short: "Print a uni-config's record: the document without its secrets' values",
	Long: `Print the record of a uni-config: the document with every secret value
dropped and every secret version kept. It is non-secret and reproducible: what
a pipeline keeps as a candidate and, once the deployment's checks pass, as known
good, identified by its digest (uni-config digest). Promotion and rollback apply
a known-good record with the values of the versions it names, as it is.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		uc, err := readUniConfigArg(cmd, args[0])
		if err != nil {
			return err
		}
		data, err := protoOperatorV1.UniConfigToYAML(RecordUniConfig(uc))
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(data)
		return err
	},
}

var uniConfigDigestCmd = &cobra.Command{
	Use:   "digest <uni-config|->",
	Short: "Print the digest that identifies a uni-config: its record's",
	Long: `Print sha256:<hex> of the uni-config's record (uni-config record), its
deterministic binary encoding: the same for the record and for the document
applied with its secrets' values, so a known-good record and what runs from it
are the same digest.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		uc, err := readUniConfigArg(cmd, args[0])
		if err != nil {
			return err
		}
		digest, err := UniConfigDigest(uc)
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), digest)
		return nil
	},
}

var uniConfigShowCmd = &cobra.Command{
	Use:   "show --redacted <uni-config|->",
	Short: "Show a uni-config's redacted view, the only form a person or a model is shown",
	Long: `Show the uni-config through the generated RedactUniConfig: every secret
value is REDACTED (an unset one stays empty), every secret version is named.
It is deterministic, so two records' views diff. --redacted is required: there
is no other view.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !showRedacted {
			return fmt.Errorf("show prints only the redacted view: pass --redacted")
		}
		uc, err := readUniConfigArg(cmd, args[0])
		if err != nil {
			return err
		}
		data, err := RedactedUniConfig(uc)
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(data)
		return err
	},
}
