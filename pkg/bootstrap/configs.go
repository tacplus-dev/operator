package bootstrap

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// BuildConfigOutput writes all generated service configs as individual YAML files
// to <cfgDir>/configs/. These files are consumed by Helm chart generation or
// directly mounted into containers.
func BuildConfigOutput(cfgDir string) error {
	dc, err := buildDeployConfigs(cfgDir, nil, nil, nil, 0)
	if err != nil {
		return err
	}
	return writeConfigOutput(cfgDir, dc)
}

// writeConfigOutput is BuildConfigOutput for the configs dc already built.
func writeConfigOutput(cfgDir string, dc *DeployConfigs) error {
	configsDir := filepath.Join(cfgDir, "configs")

	if err := os.MkdirAll(configsDir, configDirMode); err != nil {
		return fmt.Errorf("creating configs directory: %w", err)
	}

	if err := writeConfigFile(filepath.Join(configsDir, "ca.pem"), dc.CACertPEM); err != nil {
		return fmt.Errorf("writing ca.pem: %w", err)
	}

	// 0600, like every service config below: a kernel bootstrap config carries
	// the node's TLS private key and its signing CA key.
	for i, bsYAML := range dc.BootstrapYAMLs {
		name := dc.BootstrapNames[i]
		if err := os.WriteFile(filepath.Join(configsDir, name+".yaml"), bsYAML, 0600); err != nil {
			return fmt.Errorf("writing %s.yaml: %w", name, err)
		}
	}

	// One per pod, keyed as the chart reads it (DeployConfigs.PodConfigs):
	// the services' shared <svc>.yaml files of before are retired below.
	serviceFiles := map[string][]byte{}
	for name, data := range dc.PodConfigs {
		serviceFiles[name] = data
	}

	for svc, data := range serviceFiles {
		if err := os.WriteFile(filepath.Join(configsDir, svc+".yaml"), data, 0600); err != nil {
			return fmt.Errorf("writing %s.yaml: %w", svc, err)
		}
	}

	// Retire configs for services the topology no longer deploys.
	//
	// This function only ever wrote, and PackBundle re-ingests every *.yaml it
	// finds here, so a service removed from the topology kept being shipped
	// forever with the config it had on the day it was removed. anthropic-proxy
	// was retired with the rest of proto-app and its config was still being
	// packed into every bundle weeks later.
	//
	// Only *.yaml is considered, so hand-kept files with other suffixes (e.g. a
	// .bak) survive; ca.pem and the bootstrapN configs are written above and are
	// therefore in the keep set.
	keep := map[string]bool{"ca.pem": true}
	for name := range serviceFiles {
		keep[name+".yaml"] = true
	}
	for _, name := range dc.BootstrapNames {
		keep[name+".yaml"] = true
	}
	entries, err := os.ReadDir(configsDir)
	if err != nil {
		return fmt.Errorf("reading configs directory: %w", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".yaml") || keep[name] {
			continue
		}
		if err := os.Remove(filepath.Join(configsDir, name)); err != nil {
			return fmt.Errorf("removing stale config %s: %w", name, err)
		}
		fmt.Printf("removed stale service config: configs/%s\n", name)
	}

	return nil
}
