package bootstrap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/helm"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoServicesConfig "github.com/tacplus-dev/operator/tacplus/types/generated/services_config"
	protoEventbus "github.com/tacplus-dev/operator/tacplus/types/services/eventbus"
	protoGateway "github.com/tacplus-dev/operator/tacplus/types/services/gateway"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoStratum "github.com/tacplus-dev/operator/tacplus/types/services/stratum"
	protoHost "github.com/tacplus-dev/operator/tacplus/types/sys/host"
	protoX509 "github.com/tacplus-dev/operator/tacplus/types/sys/x509"
)

// stratumMaxLineBytes is Stratum's local_journal.max_line_bytes: the largest
// journal line, one write's operation in JSON. A write whose line would be
// larger is refused (INVALID_ARGUMENT) before it is sequenced, never
// truncated. 16 MiB is four times a default gRPC message: room for its JSON
// form (base64 bytes, escaped strings) in all but pathological writes.
const stratumMaxLineBytes = 16 << 20

// stratumMaxCheckpointBytes is Stratum's local_journal.max_checkpoint_bytes,
// which Stratum validates (at least 1) and does not use yet: a baseline has
// no cap but the 2 GiB a strict snapshot read allows (stratum#87,
// docs/DURABILITY.md). 1 GiB, half of that.
const stratumMaxCheckpointBytes = 1 << 30

// DeployConfigs holds all generated per-service configurations.
type DeployConfigs struct {
	CACertPEM      []byte
	BootstrapNames []string
	BootstrapYAMLs [][]byte
	// PodConfigs holds the bootstrap YAML of every pod the chart renders but
	// kernel's, keyed as the chart reads them (helm.BootstrapPod.ConfigKey:
	// gateway0, eventbus1, stratum-acme0, redo0, tenantecho-acme0). A
	// service's pods differ only in their own fields: advertise_host, a
	// StatefulSet member's instance_id, and eventbus's and stratum's
	// listen_address host (podConfig).
	PodConfigs  map[string][]byte
	GatewayOpts GatewayOptions
	Cfg         *protoOperator.Config
	// Kernel is the kernel Config every node's bootstrap is built from, its
	// defaults applied: what the chart must agree with kernel on (its member
	// port, helm.KernelMemberPort) comes from here.
	Kernel *protoKernel.Config

	// OperatorBootstrapConfig is the operator's OWN chassis grpcconfig.Config —
	// the same shape every other service gets, built from the same kernel
	// endpoints, trusted CAs and SPIFFE fields. Nothing else generates this file
	// for it: it is the thing that generates everyone else's. Carries no private
	// key (bootstrap is a projected k8s token). In cluster the operator uses
	// it to read kernel's tenant records (startKernelConfigState).
	OperatorBootstrapConfig []byte
}

// BuildDeployConfigs loads config from cfgDir, generates crypto if needed, builds all
// per-service configs, and returns them in a DeployConfigs struct.
func BuildDeployConfigs(cfgDir string) (*DeployConfigs, error) {
	return buildDeployConfigs(cfgDir, nil, nil, nil, 0)
}

// buildDeployConfigs is BuildDeployConfigs with kernel's delegates extended by
// recordTenants, whose tids recordTids gives (see buildKernelConfigProto).
// gateways, when not 0, is the number of gateway replicas the chart renders in
// place of topology.gateway_nodes (--gateways, or the reconciler's
// helm.GatewayReplicas), so there is a bootstrap for each.
func buildDeployConfigs(cfgDir string, pkiOverride *protoOperator.PKI, recordTenants []string, recordTids map[string]string, gateways int32) (*DeployConfigs, error) {
	cfg, err := LoadConfig(cfgDir)
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	if err := deployment.Validate(cfg); err != nil {
		return nil, err
	}
	if err := validateTenantTypes(cfg); err != nil {
		return nil, err
	}
	if err := helm.ValidateStratumMembers(cfg); err != nil {
		return nil, err
	}
	// The fleet's public roots, for every bootstrap file the chassis reads as
	// grpcconfig.Config (tacplus#1300), checked before anything is written.
	// Kernel's bootstrap is a kernel.Config, which has no such field: kernel
	// pins its external CAs in root_certs. An expired root is rendered: the
	// chassis skips it.
	publicRootsText, err := readPublicRoots(cfgDir)
	if err != nil {
		return nil, err
	}
	publicRoots, _, err := parsePublicRoots(publicRootsText, time.Now())
	if err != nil {
		return nil, err
	}
	// Where the platform runs; every endpoint below names it in full.
	ns := deployment.PlatformNamespace(cfg)
	if pkiOverride != nil {
		pki, ok := proto.Clone(pkiOverride).(*protoOperator.PKI)
		if !ok {
			return nil, fmt.Errorf("cloning cached pki")
		}
		cfg.Pki = pki
	}

	if cfg.Topology == nil {
		return nil, fmt.Errorf("no topology configured — run 'schematic-operator init cluster' first")
	}

	deployList, err := LoadDeployList(cfgDir)
	if err != nil {
		return nil, err
	}
	FilterTopology(cfg.Topology, deployList)

	t := cfg.Topology

	nodeCount := int(t.KernelNodes)

	kernelConfig, err := buildKernelConfigProto(cfgDir, recordTenants, recordTids)
	if err != nil {
		return nil, fmt.Errorf("building kernel config: %w", err)
	}
	protoKernel.ConfigDefaults(kernelConfig)
	// kernel.ConfigDefaults only defaults kernel's own scalar fields; it does
	// not recurse into Configs, the holder kernel re-seeds every service's
	// ConfigState from. Default each entry there too, or a service the bundle
	// does not mention boots against an all-zero config.
	if kernelConfig.Configs == nil {
		kernelConfig.Configs = &protoServicesConfig.Services{}
	}
	if err := ApplyServicesHolderDefaults(kernelConfig.Configs, DeployedKernelAuthServices(cfg)); err != nil {
		return nil, err
	}
	// stratum's seed_members is not in its holder entry: each tenant's are in
	// its tenant-scope StratumTenantConfig (stratum#26), which kernel fills
	// from its bootstrap tenants (kernel#34; addBootstrapTenants below).
	// redo's data_dir is where the chart mounts its volume.
	if rc := kernelConfig.Configs.RedoConfig; rc != nil {
		rc.DataDir = helm.RedoDataDir
	}
	// stratum's local_journal is where the chart mounts each member's own claim
	// (stratum#87): a Stratum without it refuses to start, and every tenant
	// has one, so its holder entry must be there. The operator
	// owns all of it: the claim's mount and the quorum are the chart's.
	sc := kernelConfig.Configs.StratumConfig
	if sc == nil {
		return nil, fmt.Errorf("kernel's services holder has no stratum entry to carry local_journal")
	}
	sc.LocalJournal = &protoStratum.LocalJournal{
		DiskDir:            helm.StratumJournalDir,
		MaxLineBytes:       stratumMaxLineBytes,
		MaxCheckpointBytes: stratumMaxCheckpointBytes,
		MinDurableCopies:   helm.StratumMinDurableCopies,
	}
	spiffeTrustDomain := kernelConfig.GetSpiffeTrustDomain()
	// operator.Config.spiffe_prefix must equal kernel's trust domain; the
	// holder's operator entry is otherwise left at its local.dev default.
	if oc := kernelConfig.Configs.OperatorConfig; oc != nil {
		oc.SpiffePrefix = spiffeTrustDomain
	}
	spiffeLocationPath := kernelConfig.GetLocationPath()
	kernelSpiffeURI, err := KernelServiceSpiffeURI(spiffeTrustDomain)
	if err != nil {
		return nil, err
	}

	// Generate or rotate crypto if the cluster has no TLS certs yet, or if
	// existing kernel certs predate the canonical SPIFFE service URI.
	cryptoUpdated := false
	if KernelTLSNeedsRegeneration(cfg, nodeCount, 0, kernelSpiffeURI) {
		if hasClusterCAKey(cfg) {
			if err := GenerateKernelTLS(cfg, nodeCount, 0, cfg.Fqdn, spiffeTrustDomain); err != nil {
				return nil, fmt.Errorf("regenerating kernel TLS material: %w", err)
			}
		} else if err := GenerateCrypto(cfg, nodeCount, 0, cfg.Fqdn, spiffeTrustDomain); err != nil {
			return nil, fmt.Errorf("generating crypto material: %w", err)
		}
		cryptoUpdated = true
	}
	// A crypto.yaml written before kmaker was retired (#16) still holds
	// pki.kmaker_signing_ca, a CA private key nothing uses any more. Loading
	// ignores the reserved field; only rewriting the file drops the key.
	if cryptoHoldsRetiredKeys(cfgDir) {
		cryptoUpdated = true
	}
	// Defer crypto save until after all crypto mutations (including gateway external TLS).

	caCertPEM, err := RootCACertPEM(cfg)
	if err != nil {
		return nil, fmt.Errorf("extracting root CA PEM: %w", err)
	}
	// Write ca.pem for tools that need it. Non-fatal: the reconciler runs in a
	// read-only config dir so the write may fail, but the cert is still returned
	// in DeployConfigs.CACertPEM for callers that need it.
	_ = writeConfigFile(filepath.Join(cfgDir, "ca.pem"), caCertPEM)

	if cfg.Pki.ClusterCa != nil {
		kernelConfig.ClusterCa = cfg.Pki.ClusterCa.Chain
	}

	// Root-admin bootstrap cred_pairs come from operator.yaml. Render
	// them into kernel's config so kernel can authenticate TenantAdmin
	// RPCs (CreateTenant, DeleteTenant, ListTenants) after boot. The
	// operator itself does not store the private keys — they live with
	// the cluster/root admin / CI pipeline.
	if len(cfg.RootCredPairs) > 0 {
		kernelConfig.RootCredPairs = cfg.RootCredPairs
	}

	// The tenants the chart renders for: operator.yaml's, and those only
	// kernel's records hold, with their tids (the reconciler's chartConfig).
	chartCfg := withRecordTenants(cfg, recordTenants, recordTids)

	// operator.yaml's tenants with their tids, so kernel keeps as each
	// tenant's id the one its namespace was rendered with (kernel#3), and every
	// tenant's Stratum seed members.
	if err := addBootstrapTenants(kernelConfig, chartCfg); err != nil {
		return nil, err
	}
	// The tenant types the fleet declares (tacplus#1273), as kernel enforces them.
	kernelConfig.TenantTypes = cfg.GetTenantTypes()

	// Assemble kernel trusted CAs: root + cluster + signing CAs.
	// Kernel needs these for S2S TLS verification (e.g. kernel → OPA).
	if cfg.Pki.RootCa != nil {
		kernelConfig.TrustedCas = append(kernelConfig.TrustedCas, cfg.Pki.RootCa.Chain...)
	}
	if cfg.Pki.ClusterCa != nil {
		kernelConfig.TrustedCas = append(kernelConfig.TrustedCas, cfg.Pki.ClusterCa.Chain...)
	}
	for _, sc := range cfg.Pki.NodeSigningCa {
		if len(sc.Chain) > 0 {
			kernelConfig.TrustedCas = append(kernelConfig.TrustedCas, sc.Chain[0])
		}
	}

	if kernelConfig.Configs != nil && kernelConfig.Configs.EventbusConfig != nil {
		if kernelConfig.Configs.EventbusConfig.NodeRole == protoEventbus.KafkaNodeRole_KAFKA_ROLE_UNDEFINED {
			kernelConfig.Configs.EventbusConfig.NodeRole = protoEventbus.KafkaNodeRole_KAFKA_ROLE_COMBINED
		}
		if kernelConfig.Configs.EventbusConfig.ClusterSeed == "" {
			kernelConfig.Configs.EventbusConfig.ClusterSeed = "cluster"
		}
	}

	// Assemble trusted CAs: root + cluster + per-node signing CAs.
	var trustedCAs []*protoX509.X509Cert
	if cfg.Pki.RootCa != nil {
		trustedCAs = append(trustedCAs, cfg.Pki.RootCa.Chain...)
	}
	if cfg.Pki.ClusterCa != nil {
		trustedCAs = append(trustedCAs, cfg.Pki.ClusterCa.Chain...)
	}
	for _, sc := range cfg.Pki.NodeSigningCa {
		if len(sc.Chain) > 0 {
			trustedCAs = append(trustedCAs, sc.Chain[0])
		}
	}

	// Full service names: a service in a tenant namespace resolves a short name
	// in its own namespace, not in the platform's (#3).
	kernelEndpoints := make([]*protoHost.Host, nodeCount)
	for i := range nodeCount {
		kernelEndpoints[i] = &protoHost.Host{Host: deployment.ServiceHost(fmt.Sprintf("kernel-%d.kernel", i), ns), Port: int32(protoKernel.DefaultListenerPort)}
	}

	buildSvc := func(name string, extra func(map[string]any)) ([]byte, error) {
		fields, err := BuildBackendFields(trustedCAs, publicRoots, kernelEndpoints, spiffeTrustDomain, spiffeLocationPath)
		if err != nil {
			return nil, fmt.Errorf("building %s config: %w", name, err)
		}
		applyServiceDefaults(fields)
		if extra != nil {
			extra(fields)
		}
		return yaml.Marshal(fields)
	}

	// echo takes the plain bootstrap shape -- no state, no S2S deps, no extras.
	echoConfigYAML, err := buildSvc("echo", nil)
	if err != nil {
		return nil, err
	}

	// messaging and mailbox take the same plain shape: their eventbus and
	// stratum access is s2s, routed through kernel by the generated
	// ServiceManager, so nothing extra belongs in the bootstrap config.
	messagingConfigYAML, err := buildSvc("messaging", nil)
	if err != nil {
		return nil, err
	}

	mailboxConfigYAML, err := buildSvc("mailbox", nil)
	if err != nil {
		return nil, err
	}

	// The application's own services take the same plain shape, plus the
	// shared llm_credential value for any service named in
	// llm_credential_services. A service that needs more (state, S2S deps) is
	// not expressible yet; see the helm generator's app-service block.
	llmCredentialTargets := map[string]bool{}
	for _, name := range cfg.GetLlmCredentialServices() {
		llmCredentialTargets[name] = true
	}
	// One base per service: a tenant-owned service's instances
	// ("<svc>-<tenant>") read the same bytes but for their pod's own fields
	// (podConfigs) — nothing in a service's bootstrap config names its tenant;
	// kernel derives that from the delegate.
	bases := map[string][]byte{}
	for _, name := range AppServiceNames(cfg) {
		var extra func(map[string]any)
		if cfg.GetLlmCredential() != "" && llmCredentialTargets[name] {
			extra = func(fields map[string]any) {
				fields["llm_credential"] = cfg.GetLlmCredential()
			}
		}
		y, err := buildSvc(name, extra)
		if err != nil {
			return nil, fmt.Errorf("building config for app service %q: %w", name, err)
		}
		bases[name] = y
	}

	gatewayOpts := LoadGatewayOptions(filepath.Join(cfgDir, "services"))
	// Every public name, fqdn first. The OIDC issuer is built from fqdn alone
	// (Issuer) and extra_hostnames never reaches it. The gateway serves one
	// certificate and has no SNI selection, so extra_hostnames must stay empty
	// (decisions/extra-hostnames-2026-09-30.md).
	publicHostnames := append([]string{cfg.Fqdn}, cfg.GetExtraHostnames()...)
	if cfg.Fqdn != "" {
		gatewayOpts.Hostnames = publicHostnames
	}

	// Ensure gateway has a cluster-CA external TLS cert. The gateway serves
	// the chain it is given (CERT_CHAIN, its only mode) and hot-swaps a new
	// one when its config carries it: the deployment's pipeline delivers the
	// public certificate that way (tacplus-dev/roadmap
	// decisions/certificates-by-pipeline-2026-11-03.md).
	if cfg.Fqdn != "" {
		gwTLSGenerated, err := EnsureGatewayExternalTLS(cfg, cfg.Fqdn)
		if err != nil {
			return nil, fmt.Errorf("ensuring gateway external TLS: %w", err)
		}
		if gwTLSGenerated {
			cryptoUpdated = true
		}
		certPEM, keyPEM, err := GatewayExternalTLSPEM(cfg)
		if err != nil {
			return nil, fmt.Errorf("extracting gateway external TLS PEM: %w", err)
		}
		gatewayOpts.ExternalCertPEM = certPEM
		gatewayOpts.ExternalKeyPEM = keyPEM
		if cfg.Pki.RootCa != nil {
			gatewayOpts.RootCAs = cfg.Pki.RootCa.Chain
		}
	}

	// Propagate operator-derived gateway TLS fields into kernel's services
	// holder so that kernel serves the complete gateway config at runtime.
	// BuildKernelConfigProto only loads the sparse services/gateway.yaml
	// (enable_tcp/enable_quic); the external TLS fields are computed here
	// from the operator's PKI and must be injected before kernel serializes.
	{
		if kernelConfig.Configs == nil {
			kernelConfig.Configs = &protoServicesConfig.Services{}
		}
		if kernelConfig.Configs.GatewayConfig == nil {
			kernelConfig.Configs.GatewayConfig = &protoGateway.Config{}
			protoGateway.ConfigDefaults(kernelConfig.Configs.GatewayConfig)
		}
		gwCfg := kernelConfig.Configs.GatewayConfig
		gwCfg.ExternalTlsMode = protoGateway.ExternalTlsMode_EXTERNAL_TLS_MODE_CERT_CHAIN
		// The edge forwards no port 80, so nothing binds a plaintext listener.
		gwCfg.HttpListener = nil
		gwCfg.ExternalHostnames = gatewayOpts.Hostnames
		gwCfg.ExternalCertPem = gatewayOpts.ExternalCertPEM
		gwCfg.ExternalKeyPem = gatewayOpts.ExternalKeyPEM
		gwCfg.RootCa = gatewayOpts.RootCAs
	}

	// Seed the real llm_credential into kernel's services holder for every
	// service named in llm_credential_services. Kernel writes each holder entry
	// to that service's ConfigState boundary on config load, and the generated
	// chassis takes a service's typed Config only from there — the copy injected
	// into the service's own bootstrap YAML above is never read for this field.
	// The list is config-driven, so the holder entry is resolved by name
	// (<service>_config) rather than hardcoded per service.
	//
	// THIS IS THE SAME EXPOSURE blobstore's token_hmac_key had, and it is still
	// here on purpose. The combined seed is one blob every config-holder in the
	// fleet can read, so this hands the fleet's one real LLM API key to every
	// service. The fix is identical to blobstore's — move the field off
	// llmproxy.Config onto an llmproxy.Secrets message and deliver it with
	// serviceSpec.SecretFields, which delivers the pipeline Secret as the file
	// the chassis reads at SECRETS_PATH (pkg/helm/generator.go).
	// It cannot be made here: llmproxy.proto lives in the application proto repo,
	// not in platform/proto. Removing the seed WITHOUT that proto change is a
	// known outage: llmproxy reads this field from ConfigState and nowhere else,
	// and ran with an empty key answering 401 the last time it only reached the
	// bootstrap YAML (TestKernelBootstrapSeedsLlmCredentialIntoServicesHolder).
	if cred := cfg.GetLlmCredential(); cred != "" {
		if kernelConfig.Configs == nil {
			kernelConfig.Configs = &protoServicesConfig.Services{}
		}
		holder := kernelConfig.Configs.ProtoReflect()
		for _, name := range cfg.GetLlmCredentialServices() {
			fd := holder.Descriptor().Fields().ByName(protoreflect.Name(name + "_config"))
			if fd == nil || fd.Message() == nil {
				return nil, fmt.Errorf("llm_credential_services names %q, but kernel's services holder has no %s_config entry", name, name)
			}
			svcCfg := holder.Mutable(fd).Message()
			credFd := svcCfg.Descriptor().Fields().ByName("llm_credential")
			if credFd == nil || credFd.Kind() != protoreflect.StringKind {
				return nil, fmt.Errorf("llm_credential_services names %q, but its Config declares no llm_credential string field", name)
			}
			svcCfg.Set(credFd, protoreflect.ValueOfString(cred))
		}
	}

	// Save crypto after all mutations (kernel TLS, gateway external TLS).
	if cryptoUpdated {
		if err := SaveCrypto(cfgDir, cfg); err != nil {
			if !isReadOnlyConfigWriteError(err) {
				return nil, fmt.Errorf("saving crypto: %w", err)
			}
		}
	}

	gatewayConfigYAML, err := BuildGatewayServiceConfig(
		trustedCAs, publicRoots, gatewayOpts, spiffeTrustDomain, spiffeLocationPath, kernelEndpoints...,
	)
	if err != nil {
		return nil, fmt.Errorf("building gateway config: %w", err)
	}

	oauthConfigYAML, err := buildSvc("oauth", nil)
	if err != nil {
		return nil, err
	}

	// eventbus's listen_address names its replica (podConfig), as stratum's
	// does: below.
	eventbusConfigYAML, err := buildSvc("eventbus", func(f map[string]any) {
		f["listen_address"] = map[string]any{"host": "0.0.0.0", "port": int64(8443)}
	})
	if err != nil {
		return nil, err
	}

	// msggateway, anthropic and openai used to have their configs built here.
	// They were application services, not platform: schematic is the base an
	// application is built ON, so they moved out of this repo entirely.

	opaConfigYAML, err := buildSvc("opa", nil)
	if err != nil {
		return nil, err
	}

	// The operator's own bootstrap config — same construction as every other
	// service's, so there is exactly one way a kernel endpoint is computed.
	// Its identity presents the kernel token its chart projects, named in
	// k8s_token_file as every service's is (BuildBackendFields, #75).
	operatorBootstrapYAML, err := buildSvc("operator", nil)
	if err != nil {
		return nil, err
	}

	// member_port is a bootstrap setting, and stratum's generated
	// ServiceManager refuses to start without it (stratum declares
	// spec.member_port, tacplus#212; seatrials, 2026-11-27: every stratum pod
	// ended "grpcconfig.member_port.listen_address and target_address are
	// required"). The member port listens where the chart sends the members
	// (the seed_members' port) and forwards to Hazelcast on loopback. Its
	// listen_address names its member (podConfig).
	stratumConfigYAML, err := buildSvc(stratumServiceName, func(f map[string]any) {
		f["listen_address"] = map[string]any{"host": "0.0.0.0", "port": int64(8443)}
		f["member_port"] = map[string]any{
			"listen_address": map[string]any{"host": "0.0.0.0", "port": int64(helm.StratumMemberPort)},
			"target_address": map[string]any{"host": "127.0.0.1", "port": int64(helm.StratumMemberTargetPort)},
		}
	})
	if err != nil {
		return nil, err
	}

	// timedb and graphdb went to the boneyard 2026-08-25 (BIG GOAL 3, first
	// move #1): out of the fleet build, protos deleted, no image published.

	// redo takes the plain shape: its typed Config comes from the holder.
	redoConfigYAML, err := buildSvc(redoServiceName, nil)
	if err != nil {
		return nil, err
	}

	for name, data := range map[string][]byte{
		"echo": echoConfigYAML, "messaging": messagingConfigYAML, "mailbox": mailboxConfigYAML,
		"gateway": gatewayConfigYAML, "eventbus": eventbusConfigYAML, "oauth": oauthConfigYAML,
		"opa": opaConfigYAML, stratumServiceName: stratumConfigYAML, redoServiceName: redoConfigYAML,
	} {
		bases[name] = data
	}
	podConfigs, err := buildPodConfigs(chartCfg, gateways, bases)
	if err != nil {
		return nil, err
	}

	// Per-node kernel bootstrap configs.
	members := make([]*protoHost.Host, nodeCount)
	for i := range nodeCount {
		members[i] = &protoHost.Host{Host: deployment.ServiceHost(fmt.Sprintf("kernel-%d.kernel", i), ns), Port: int32(protoKernel.DefaultHazelcastListenerPort)}
	}

	var bootstrapYAMLs [][]byte
	var bootstrapNames []string
	for i := range nodeCount {
		nodeConfig := proto.Clone(kernelConfig).(*protoKernel.Config)
		nodeConfig.ClusterName = "kernel"
		nodeConfig.Listener = &protoHost.Host{Host: "0.0.0.0", Port: int32(protoKernel.DefaultListenerPort)}
		nodeConfig.Members = members
		nodeConfig.NodeCount = int32(nodeCount)
		nodeConfig.PartitionCount = 271
		nodeConfig.HazelcastListener = &protoHost.Host{Host: "0.0.0.0", Port: int32(protoKernel.DefaultHazelcastListenerPort)}
		nodeConfig.Tls = cfg.Pki.NodeTls[i]
		if i < len(cfg.Pki.NodeSigningCa) {
			nodeConfig.SigningCa = cfg.Pki.NodeSigningCa[i]
		}
		// Override disk_dir to match the Helm PVC mount path (/app/data).
		// The default "data/kernel" resolves to /data/kernel in the container
		// (working dir is /), which is not the mounted volume.
		nodeConfig.DiskDir = "/app/data/kernel"

		bsYAML, err := protoKernel.ConfigToYAML(nodeConfig)
		if err != nil {
			return nil, fmt.Errorf("marshaling bootstrap config %d: %w", i, err)
		}
		bootstrapNames = append(bootstrapNames, fmt.Sprintf("bootstrap%d", i))
		bootstrapYAMLs = append(bootstrapYAMLs, bsYAML)
	}

	dc := &DeployConfigs{
		CACertPEM:               caCertPEM,
		BootstrapNames:          bootstrapNames,
		BootstrapYAMLs:          bootstrapYAMLs,
		PodConfigs:              podConfigs,
		GatewayOpts:             gatewayOpts,
		Cfg:                     cfg,
		Kernel:                  kernelConfig,
		OperatorBootstrapConfig: operatorBootstrapYAML,
	}

	// Every artifact above is a serialized proto its consumer validates at
	// boot. Check that here, so a required field the generator stopped
	// emitting fails generation instead of a pod's boot.
	if err := ValidateDeployConfigs(dc); err != nil {
		return nil, err
	}

	return dc, nil
}

// withRecordTenants is cfg with recordTenants appended to its tenants and
// recordTids added to its tenant_ids: the config the chart renders, its
// record tenants' instances included. cfg itself is not changed.
func withRecordTenants(cfg *protoOperator.Config, recordTenants []string, recordTids map[string]string) *protoOperator.Config {
	if len(recordTenants) == 0 && len(recordTids) == 0 {
		return cfg
	}
	out := proto.Clone(cfg).(*protoOperator.Config)
	out.Tenants = append(out.Tenants, recordTenants...)
	if len(recordTids) > 0 && out.TenantIds == nil {
		out.TenantIds = map[string]string{}
	}
	for tenant, tid := range recordTids {
		out.TenantIds[tenant] = tid
	}
	return out
}

// addBootstrapTenants lists in kernel's Config.tenants every tenant of cfg
// that has a Stratum (helm.StratumTenants), with that Stratum's seed members
// (kernel#34): kernel writes them into the tenant's TenantConfig.stratum at
// every boot. An existing seed can acquire its first pin from tenant_ids,
// but an existing workload trust must already identify its own tenant.
// A tenant's entry carries its tenant_typing (tacplus#1273): one without is
// a tenant kernel already holds, which keeps the type its record holds.
func addBootstrapTenants(kernelConfig *protoKernel.Config, cfg *protoOperator.Config) error {
	listed := make(map[string]*protoKernel.BootstrapTenant, len(kernelConfig.GetTenants()))
	for _, t := range kernelConfig.GetTenants() {
		name := t.GetName()
		if _, exists := listed[name]; exists {
			return fmt.Errorf("duplicate bootstrap tenant %q", name)
		}
		if tid := cfg.GetTenantIds()[name]; tid != "" {
			if t.GetTid() != "" && t.GetTid() != tid {
				return fmt.Errorf("tenant %q: kernel.yaml lists tid %s, operator.yaml %s", name, t.GetTid(), tid)
			}
			t.Tid = tid
		}
		listed[name] = t
	}
	for _, name := range helm.StratumTenants(cfg) {
		t, exists := listed[name]
		if !exists {
			t = &protoKernel.BootstrapTenant{Name: name, Tid: cfg.GetTenantIds()[name]}
			listed[name] = t
			kernelConfig.Tenants = append(kernelConfig.Tenants, t)
		}
		if typing, ok := cfg.GetTenantTyping()[name]; ok {
			if t.GetTenantType() != "" && (t.GetTenantType() != typing.GetTenantType() || !slices.Equal(t.GetServices(), typing.GetServices())) {
				return fmt.Errorf("tenant %q: kernel.yaml types it %q selecting %v, operator.yaml tenant_typing %q selecting %v",
					name, t.GetTenantType(), t.GetServices(), typing.GetTenantType(), typing.GetServices())
			}
			t.TenantType, t.Services = typing.GetTenantType(), typing.GetServices()
		}
		t.StratumSeedMembers = helm.StratumSeedMembers(cfg, name)
	}
	for _, t := range kernelConfig.GetTenants() {
		switch t.GetName() {
		case deployment.RestoreTenant:
			return fmt.Errorf("restore cannot be configured as a bootstrap tenant")
		default:
			if err := deployment.ValidateTenantTid(t.GetName(), t.GetTid()); err != nil {
				return fmt.Errorf("bootstrap tenant %q: %w", t.GetName(), err)
			}
		}
	}
	for _, d := range kernelConfig.GetDelegates() {
		name := tenantFromNamespace(d.GetTenantNamespace())
		if d.GetTenantNamespace() != "" && (name == "" || d.GetTenantNamespace() != tenantNamespacePrefix+name || strings.Contains(name, "/")) {
			return fmt.Errorf("delegate %q requires a canonical tenant namespace", d.GetName())
		}
		expected := cfg.GetTenantIds()[name]
		if expected == "" {
			expected = listed[name].GetTid()
		}
		if name != "" && deployment.IsRetiredPeopleDelegate(name, d.GetTid(), expected) {
			return deployment.RetiredPeopleError(fmt.Sprintf("kernel.yaml (delegate %q in %s)", d.GetName(), d.GetTenantNamespace()))
		}
		switch name {
		case "":
			if d.GetTid() != "" {
				return fmt.Errorf("platform delegate %q cannot carry a tenant ID", d.GetName())
			}
			continue
		case deployment.RestoreTenant:
			expected = deployment.RestoreTid
		default:
			if err := deployment.ValidateTenantTid(name, d.GetTid()); err != nil {
				return fmt.Errorf("delegate %q in tenant %q: %w", d.GetName(), name, err)
			}
		}
		if d.GetTid() != "" && expected != "" && d.GetTid() != expected {
			return fmt.Errorf("delegate %q: tenant %q changed ID, reissue the delegate", d.GetName(), name)
		}
	}
	return nil
}

func isReadOnlyConfigWriteError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)
}

func hasClusterCAKey(cfg *protoOperator.Config) bool {
	return cfg != nil &&
		cfg.Pki != nil &&
		cfg.Pki.ClusterCa != nil &&
		len(cfg.Pki.ClusterCa.Chain) > 0 &&
		cfg.Pki.ClusterCa.Key != nil
}

// FilterTopology zeros out node counts for services not in the allowed set.
// No-op if allowed is nil.
func FilterTopology(t *protoOperator.Topology, allowed map[string]bool) {
	if allowed == nil {
		return
	}
	check := func(name string, count *int32) {
		if !allowed[name] {
			*count = 0
		}
	}
	check("kernel", &t.KernelNodes)
	check("eventbus", &t.EventbusNodes)
	check("gateway", &t.GatewayNodes)
	check("oauth", &t.OauthNodes)
	check("opa", &t.OpaNodes)
	check("echo", &t.EchoNodes)
	check("messaging", &t.MessagingNodes)
	check("mailbox", &t.MailboxNodes)
}

// ServiceConfigValues converts a DeployConfigs into a Helm values map.
// Each entry is keyed by pod (kernel0, gateway0, stratum-acme1) and contains
// {"config": yaml-string}, matching the {{ index .Values "<key>" "config" }}
// lookups in the chart templates.
func ServiceConfigValues(dc *DeployConfigs) map[string]interface{} {
	vals := map[string]interface{}{}

	// kernel — one config per replica (each has its own TLS cert and node index)
	for i, bsYAML := range dc.BootstrapYAMLs {
		vals[fmt.Sprintf("kernel%d", i)] = map[string]interface{}{"config": string(bsYAML)}
	}

	// Every other pod's, keyed as the chart reads it.
	for name, data := range dc.PodConfigs {
		vals[name] = map[string]interface{}{"config": string(data)}
	}

	return vals
}

// NewServiceConfigProvider returns a reconciler.ServiceConfigProvider that calls
// BuildDeployConfigs(cfgDir), with the chart's gateway count, on each invocation. If cfgDir is empty or the
// config directory is not yet fully initialized, it returns nil values (no override).
//
// records, when non-nil, reads kernel's records for this pass (a
// RecordsReader). The
// tenants it records that operator.yaml does not list (recordTenants) get
// their kernel delegates in memory and come back as ServiceConfigs.Tenants for
// the chart; nothing is written to the config dir for them.
func NewServiceConfigProvider(cfgDir string, records RecordsReader) reconciler.ServiceConfigProvider {
	return newServiceConfigProvider(cfgDir, records, false)
}

// RecordsReader reads kernel's tenant records (kernelConfigState.Records).
// read says the read happened and is complete, and only then is state
// kernel's records, which may hold no tenant at all (none is built in,
// kernel#142). A read that did not happen, failed or is incomplete is read
// false: state is never what says whether kernel's records were read. err is
// kernel refusing the operator the read.
type RecordsReader func() (state *protoKernel.ConfigState, read bool, err error)

// The directory reader distinguishes a refused read, a read that did not
// happen and a confirmed snapshot, empty or not. Only a confirmed snapshot
// completes the tenant list.
func newServiceConfigProvider(cfgDir string, records RecordsReader, activeOnly bool) reconciler.ServiceConfigProvider {
	var pkiCache *protoOperator.PKI
	return func(gateways int32) (*reconciler.ServiceConfigs, error) {
		if cfgDir == "" {
			return nil, nil
		}
		var tenants []string
		var tids map[string]string
		var complete bool
		var refused, recordsRefused error
		if records != nil {
			cfg, err := LoadConfig(cfgDir)
			if err != nil {
				return nil, err
			}
			state, read, err := records()
			recordsRefused = err
			if recordsRefused == nil && read {
				// The built-in people tenant of a kernel before 3.0 has no
				// migration (fresh 3.0 deploy): refuse it before anything is
				// rendered, so its namespace and claims are never pruned.
				if err := refuseRetiredPeople(state); err != nil {
					return nil, err
				}
				tenants, tids, refused = recordTenants(cfg, state)
				if activeOnly {
					// A recreated tenant can share a bootstrap name but not its immutable ID.
					for _, t := range state.GetTenants() {
						if pinned := cfg.GetTenantIds()[t.GetName()]; pinned != "" && pinned != t.GetTid() {
							refused = errors.Join(refused, fmt.Errorf("tenant %q: directory and operator.yaml disagree on the tenant ID; upgrade deferred", t.GetName()))
							break
						}
					}
				}
				// Only a read, never the shape of state, completes the list: an
				// empty read withdraws the last record tenant.
				complete = refused == nil
			}
		}
		dc, err := buildDeployConfigs(cfgDir, pkiCache, tenants, tids, gateways)
		if err != nil {
			return nil, err
		}
		if dc.Cfg != nil && dc.Cfg.Pki != nil {
			pki, ok := proto.Clone(dc.Cfg.Pki).(*protoOperator.PKI)
			if !ok {
				return nil, fmt.Errorf("cloning pki cache")
			}
			pkiCache = pki
		}
		return &reconciler.ServiceConfigs{
			Values:          ServiceConfigValues(dc),
			Tenants:         tenants,
			TenantIds:       tids,
			TenantsComplete: complete,
			ActiveOnly:      activeOnly,
			RefusedTenants:  refused,
			RecordsRefused:  recordsRefused,
			Kernel:          dc.Kernel,
		}, nil
	}
}
