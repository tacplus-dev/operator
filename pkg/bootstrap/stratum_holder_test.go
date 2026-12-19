package bootstrap

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoStratum "github.com/tacplus-dev/operator/tacplus/types/services/stratum"
)

// stratum's seed_members left its deployment-wide Config for the tenant-scope
// StratumTenantConfig (stratum#26), delivered through TenantConfig.stratum
// from kernel's bootstrap tenants (kernel#34, #2). What is left in the holder has no required field, so
// its entry is defaulted like every other service's: it is no longer dropped
// for want of members to name.
func TestKernelBootstrapCarriesStratumHolderDefaults(t *testing.T) {
	for name, members := range map[string]int32{"members unset": 0, "four members a tenant": 4} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := stratumTestConfig(t)
			cfg.Topology.StratumMembers = members
			if err := SaveSettings(dir, cfg); err != nil {
				t.Fatal(err)
			}
			if err := SaveCrypto(dir, cfg); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "services", "kernel.yaml"), []byte("{}\n"), 0644); err != nil {
				t.Fatal(err)
			}

			dc, err := BuildDeployConfigs(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(dc.BootstrapYAMLs) == 0 {
				t.Fatal("no kernel bootstrap YAMLs generated")
			}
			kernelCfg, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
			if err != nil {
				t.Fatal(err)
			}
			sc := kernelCfg.GetConfigs().GetStratumConfig()
			if sc == nil {
				t.Fatal("kernel holder has no stratum entry")
			}
			if got, want := sc.GetHazelcastMemoryMb(), int32(protoStratum.DefaultHazelcastMemoryMb); got != want {
				t.Errorf("stratum hazelcast_memory_mb = %d, want default %d", got, want)
			}
		})
	}
}

// Each Stratum member journals to its own claim (stratum#87), and refuses to
// start without local_journal: the holder's stratum Config names the claim's
// mount as disk_dir, both sizes, and W = 2, and passes Stratum's own
// generated validation. It is the typed Config, so it reaches every tenant's
// Stratum through kernel.
func TestKernelBootstrapCarriesStratumLocalJournal(t *testing.T) {
	dir := t.TempDir()
	cfg := stratumTestConfig(t)
	if err := SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := SaveCrypto(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services", "kernel.yaml"), []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	kernelCfg, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil {
		t.Fatal(err)
	}
	sc := kernelCfg.GetConfigs().GetStratumConfig()
	lj := sc.GetLocalJournal()
	if lj == nil {
		t.Fatal("kernel holder's stratum Config has no local_journal")
	}
	if lj.GetDiskDir() != helm.StratumJournalDir {
		t.Errorf("local_journal.disk_dir = %q, want %q, where the chart mounts each member's claim", lj.GetDiskDir(), helm.StratumJournalDir)
	}
	if lj.GetMaxLineBytes() != stratumMaxLineBytes || lj.GetMaxCheckpointBytes() != stratumMaxCheckpointBytes {
		t.Errorf("local_journal sizes = %d, %d; want %d, %d", lj.GetMaxLineBytes(), lj.GetMaxCheckpointBytes(), stratumMaxLineBytes, stratumMaxCheckpointBytes)
	}
	if lj.GetMinDurableCopies() != 2 {
		t.Errorf("local_journal.min_durable_copies = %d, want 2", lj.GetMinDurableCopies())
	}
	if err := protoStratum.ValidateConfig(sc); err != nil {
		t.Errorf("stratum Config fails its own validation: %v", err)
	}
}
