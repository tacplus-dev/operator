// Package deployment names what one deployment of the fleet owns on a
// Kubernetes cluster that several share (decisions/deployments-per-cluster-2026-10-26.md
// in tacplus-dev/roadmap, #3): its platform namespace tac-<deployment>, one
// tenant namespace tac-<deployment>-<tid> per tenant, and the in-cluster names
// of its services. Both the chart generator and the config builder name things
// through here, so the two cannot disagree.
package deployment

import (
	"errors"
	"fmt"
	"regexp"
	"sort"

	"k8s.io/apimachinery/pkg/util/validation"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// MaxNameLength is the longest deployment name: tac-<16>-<8> is 29
// characters, well inside a namespace's 63.
const MaxNameLength = 16

// NamespacePrefix starts every namespace a deployment owns.
const NamespacePrefix = "tac-"

// LegacyNamespace is Config.namespace's default: the one namespace a fleet
// used before deployments.
const LegacyNamespace = "schematic"

// The reserved tenant every deployment has, and its fixed tid. All-digit
// tids are the platform's; a minted tid starts with a letter (kernel#3). A
// personal identity tenant is not reserved: the fleet declares it, as any
// tenant (kernel#142).
const (
	RestoreTenant = "restore"
	RestoreTid    = "00000002"
)

// reservedTids are the reserved tenants' tids, by tenant name.
var reservedTids = map[string]string{RestoreTenant: RestoreTid}

// The built-in personal tenant of kernels before 3.0, retired by kernel#142:
// its name and fixed tid. They are named here only so the operator refuses a
// kernel record, kernel.yaml or cluster that still holds it: there is no
// in-place migration to 3.0 (a fresh 3.0 deploy), and pruning its namespace
// would delete every person's data. The marker exempts these two lines, and
// only them, from this package's source scan (deployment_test.go).
const (
	retiredBuiltInName = "people"   // kernel#142: retired, refused
	retiredBuiltInTid  = "00000001" // kernel#142: retired, refused
)

// IsRetiredBuiltInTid reports whether tid is the retired built-in people
// tenant's fixed tid. Kernel records and TenantNamespaces are matched by it
// alone: a 3.0 tenant of any name, people included, has a tid of its own.
func IsRetiredBuiltInTid(tid string) bool {
	return tid == retiredBuiltInTid
}

// IsRetiredPeopleDelegate reports whether a kernel.yaml delegate in tenant,
// carrying tid, was issued for the retired built-in people tenant: it carries
// that tenant's fixed tid, or it is in a tenant of its name, carries no tid,
// and the fleet gives that tenant no tid (fleetTid): a kernel.yaml before 3.0
// carried none for it, its tid being fixed. A delegate of a people tenant a 3.0
// fleet declares, with its own tid, is not one, even when it lacks the tid.
func IsRetiredPeopleDelegate(tenant, tid, fleetTid string) bool {
	return tid == retiredBuiltInTid || (tenant == retiredBuiltInName && tid == "" && fleetTid == "")
}

// RetiredPeopleError is the refusal of where, which holds the retired
// built-in people tenant.
func RetiredPeopleError(where string) error {
	return fmt.Errorf("%s holds the built-in %q tenant (tid %s) of a kernel before 3.0, which 3.0 retired (kernel#142): "+
		"there is no in-place upgrade, so the operator refuses it rather than delete that tenant's namespace and claims; "+
		"deploy 3.0 fresh and declare the personal identity tenant as a personal_identity tenant type (docs/uni-config.md)",
		where, retiredBuiltInName, retiredBuiltInTid)
}

// DeploymentLabel is the label the top pipeline sets on tac-<deployment>;
// deploymentproxy reads the deployment from it, never from the name.
const DeploymentLabel = "tacplus.dev/deployment"

// deploymentproxy's labels on a tenant namespace it made (deploymentproxy
// v0.2.0). No rendered object selects by them since #24 (the deployment
// isolation policy did); the chart tests label their tenant sources with them,
// as a cluster would.
const (
	OwnerLabel = "deploymentproxy.tacplus.dev/deployment"
	TidLabel   = "deploymentproxy.tacplus.dev/tid"
)

var (
	nameRE = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	tidRE  = regexp.MustCompile(`^[0-9a-z]{8}$`)
	digits = regexp.MustCompile(`^[0-9]+$`)
)

// ValidateName checks a deployment name: at most 16 characters of [a-z0-9-],
// starting with a letter, and ending with a letter or digit, since it ends the
// platform namespace's name.
func ValidateName(name string) error {
	if len(name) == 0 || len(name) > MaxNameLength {
		return fmt.Errorf("deployment %q: must be 1 to %d characters", name, MaxNameLength)
	}
	if !nameRE.MatchString(name) {
		return fmt.Errorf("deployment %q: must be [a-z0-9-], start with a letter and end with a letter or digit", name)
	}
	return nil
}

// ValidateTid checks a tenant id's shape: exactly 8 of [0-9a-z].
func ValidateTid(tid string) error {
	if !tidRE.MatchString(tid) {
		return fmt.Errorf("tid %q: must be exactly 8 of [0-9a-z]", tid)
	}
	return nil
}

// ValidateTenantTid checks that the permanent ID belongs to the right ID range.
func ValidateTenantTid(tenant, tid string) error {
	if err := ValidateTid(tid); err != nil {
		return fmt.Errorf("tenant %q: %w", tenant, err)
	}
	if reserved := reservedTids[tenant]; reserved != "" && tid != reserved {
		return fmt.Errorf("tenant %q is reserved: its tid is %s in every deployment, not %s", tenant, reserved, tid)
	}
	if digits.MatchString(tid) && reservedTids[tenant] == "" {
		return fmt.Errorf("tenant %q: tid %s is all digits, which is reserved for the platform", tenant, tid)
	}
	return nil
}

// Namespace is the platform namespace of deployment name.
func Namespace(name string) string {
	return NamespacePrefix + name
}

// TenantNamespace is the namespace of tenant tid in deployment name.
func TenantNamespace(name, tid string) string {
	return Namespace(name) + "-" + tid
}

// ServiceHost is the full in-cluster DNS name of host (a Service, or a
// <pod>.<headless Service>) in namespace ns. Every endpoint the operator writes
// uses it: a tenant namespace's service must reach its deployment's platform
// services, and a short name resolves only inside its own namespace.
func ServiceHost(host, ns string) string {
	return host + "." + ns + ".svc.cluster.local"
}

// PlatformNamespace is where cfg's platform services run: tac-<deployment>
// when cfg names a deployment, otherwise its namespace (default schematic).
func PlatformNamespace(cfg *protoOperator.Config) string {
	if d := cfg.GetDeployment(); d != "" {
		return Namespace(d)
	}
	if ns := cfg.GetNamespace(); ns != "" {
		return ns
	}
	return LegacyNamespace
}

// TenantNamespaceOf is where tenant's tenant-owned services run: its tenant
// namespace when cfg names a deployment, otherwise the one namespace. A tenant
// with no tid has none; Validate refuses that config.
func TenantNamespaceOf(cfg *protoOperator.Config, tenant string) string {
	d := cfg.GetDeployment()
	if d == "" {
		return PlatformNamespace(cfg)
	}
	return TenantNamespace(d, TenantTids(cfg)[tenant])
}

// PigeonsNamespaces is, by tenant name, the tenant namespace each tenant's
// pigeons run in (#3, #47): for a tenant-owned coop, its own tenant's alone;
// for a shared coop (tenant ""), every tenant cfg lists. The chart grants the
// coop a Role in exactly these, so the coop is told no namespace it cannot
// use. Empty without a deployment: there are no tenant namespaces then.
func PigeonsNamespaces(cfg *protoOperator.Config, tenant string) map[string]string {
	out := map[string]string{}
	if cfg.GetDeployment() == "" {
		return out
	}
	tenants := cfg.GetTenants()
	if tenant != "" {
		tenants = []string{tenant}
	}
	for _, t := range tenants {
		out[t] = TenantNamespaceOf(cfg, t)
	}
	return out
}

// TenantTids returns, by tenant name, the tid of every tenant that gets a
// tenant namespace: each of cfg's tenants and the reserved restore. Empty
// when cfg names no deployment: there are no tenant namespaces then.
func TenantTids(cfg *protoOperator.Config) map[string]string {
	if cfg.GetDeployment() == "" {
		return map[string]string{}
	}
	out := map[string]string{}
	for _, t := range cfg.GetTenants() {
		if tid, ok := cfg.GetTenantIds()[t]; ok {
			out[t] = tid
		}
	}
	// The reserved tenants have theirs in every deployment, listed or not.
	for t, tid := range reservedTids {
		out[t] = tid
	}
	return out
}

// Validate checks cfg's deployment, namespace and tenant ids together:
//   - deployment, when set, is a valid name, and namespace is unset, its
//     default, or tac-<deployment>;
//   - every tid is a valid one, not all digits, and no two tenants share one;
//   - a tid names a listed tenant; the reserved restore may be listed, and its
//     tid, if given, is its reserved one;
//   - with a deployment, every other tenant has a tid, and every namespace it
//     makes is a valid namespace name.
func Validate(cfg *protoOperator.Config) error {
	var errs []error
	d := cfg.GetDeployment()
	if d != "" {
		if err := ValidateName(d); err != nil {
			return err
		}
		if ns := cfg.GetNamespace(); ns != "" && ns != LegacyNamespace && ns != Namespace(d) {
			errs = append(errs, fmt.Errorf("namespace %q: a deployment's namespace is %s; leave namespace unset", ns, Namespace(d)))
		}
	}
	listed := make(map[string]bool, len(cfg.GetTenants()))
	for _, t := range cfg.GetTenants() {
		listed[t] = true
		if _, ok := cfg.GetTenantIds()[t]; !ok && d != "" && reservedTids[t] == "" {
			errs = append(errs, fmt.Errorf("tenant %q has no tid: tenant_ids must give it one (its namespace is tac-%s-<tid>)", t, d))
		}
	}
	owner := map[string]string{}
	names := make([]string, 0, len(cfg.GetTenantIds()))
	for t := range cfg.GetTenantIds() {
		names = append(names, t)
	}
	sort.Strings(names)
	for _, t := range names {
		tid := cfg.GetTenantIds()[t]
		if !listed[t] {
			errs = append(errs, fmt.Errorf("tenant_ids names %q, which tenants does not list", t))
			continue
		}
		if err := ValidateTenantTid(t, tid); err != nil {
			errs = append(errs, err)
			continue
		}
		if other, dup := owner[tid]; dup {
			errs = append(errs, fmt.Errorf("tenants %q and %q share tid %s", other, t, tid))
			continue
		}
		owner[tid] = t
		if d != "" {
			if bad := validation.IsDNS1123Label(TenantNamespace(d, tid)); len(bad) > 0 {
				errs = append(errs, fmt.Errorf("tenant %q: namespace %s: %v", t, TenantNamespace(d, tid), bad))
			}
		}
	}
	return errors.Join(errs...)
}
