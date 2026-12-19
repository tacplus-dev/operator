// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gopkg.in/yaml.v3"

	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

// uniConfigSource is --uni-config: the uni-config the command runs from, a
// file or "-" for stdin. Set, it is the operator's only input: it is expanded
// into the config directory (--dir, empty or an earlier expansion, or a private
// temporary one) before the command runs.
var uniConfigSource string

// homeDir is --home: where the process and the helm SDK keep what they keep
// under a home (HOME, HELM_CACHE_HOME, HELM_CONFIG_HOME, HELM_DATA_HOME), for a
// pod whose root filesystem is read-only. A flag the operator chart passes, not
// environment it sets: a pod's env carries nothing the uni-config does not say
// (#17).
var homeDir string

var loadedUniConfig []byte

var uniConfigTempDir string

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

// inClusterStartup reports whether cmd is the operator itself (no subcommand)
// starting in a pod. The pod is told by the API server address the kubelet
// gives every container, which is what rest.InClusterConfig goes by: the
// chart's pod sets no variable of its own (#17).
func inClusterStartup(cmd *cobra.Command) bool {
	return !cmd.HasParent() && os.Getenv("KUBERNETES_SERVICE_HOST") != "" && os.Getenv("KUBERNETES_SERVICE_PORT") != ""
}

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
	// The operator itself starting in a pod runs from its mounted document:
	// the deployment must build before anything is expanded, as it must on the
	// Secret path (useUniConfigSecret). Everything else only parses: a local
	// run's document need not be a pinned deployment, validate checks its own
	// argument, and the other subcommands work on documents that need not
	// deploy.
	if inClusterStartup(cmd) {
		if err := ValidateUniConfig(data); err != nil {
			return err
		}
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
		uniConfigTempDir = tmp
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
	Long: `Check an applied deployment uni-config from a file or standard input.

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
		// An expired public root never stops assembly, so an expiring root
		// never blocks every deploy: services skip it at boot. Refusing one is
		// the fleet's roots-file check, on the PR that changes the file.
		_, expired, err := parsePublicRoots(uc.GetPublicRootCerts(), time.Now())
		if err != nil {
			return err
		}
		for _, e := range expired {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s; services skip it\n", e)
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
		if fd == nil || (fd.Kind() != protoreflect.StringKind && field != "oauth_provider_client_secrets") {
			return fmt.Errorf("--secret-from-env: secrets.%s is not a field of secrets", field)
		}
		value, set := lookup(variable)
		if !set {
			return fmt.Errorf("--secret-from-env secrets.%s: %s is not set", field, variable)
		}
		if field == "oauth_provider_client_secrets" {
			// YAML's strict duplicate-key check also applies to JSON objects.
			var entries map[string]any
			if !json.Valid([]byte(value)) || yaml.Unmarshal([]byte(value), &entries) != nil || entries == nil {
				return fmt.Errorf("--secret-from-env secrets.%s: expected a JSON object with unique provider names", field)
			}
			providers := make(map[string]*protoOperatorV1.OAuthProviderSecret, len(entries))
			for name, raw := range entries {
				secret, ok := raw.(string)
				if !ok {
					return fmt.Errorf("--secret-from-env secrets.%s: expected string values", field)
				}
				providers[name] = &protoOperatorV1.OAuthProviderSecret{ClientSecret: secret}
			}
			uc.Secrets.OauthProviderClientSecrets = providers
			continue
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

// Each public command uses the same record and omission notices.
const uniConfigOmissionHelp = `

Records and views fail closed when a service has no generated redactor, unless
its typed config has no set string or bytes. Each omission notice includes the
sha256 of the original YAML text, so the digest still covers that service.
A record with an omitted service cannot be applied.`

var uniConfigRecordCmd = &cobra.Command{
	Use:   "record <uni-config|->",
	Short: "Print a uni-config's record: the document without its secrets' values",
	Long: `Print the deployment record with secret values dropped and secret versions
kept. A pipeline can keep this record and its digest to identify a deployment.` + uniConfigOmissionHelp,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		uc, err := readUniConfigArg(cmd, args[0])
		if err != nil {
			return err
		}
		record, err := RecordUniConfig(uc)
		if err != nil {
			return err
		}
		data, err := protoOperatorV1.UniConfigToYAML(record)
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
	Long: `Print sha256:<hex> of the record's deterministic binary encoding. The applied
document and the record made from it have the same digest.` + uniConfigOmissionHelp,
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
	Long: `Show the public form with every set secret marked REDACTED and every secret
version named. The view is deterministic so two deployments can be compared.
Pass --redacted to print it.` + uniConfigOmissionHelp,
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
