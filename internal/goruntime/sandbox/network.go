// File network.go converts IR sandbox network policies and enforces destination host/port/private-network checks.
package sandbox

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// ToContractNetworkPolicy translates an IR SandboxSpec's Network or legacy NetworkPolicy into contract.SandboxNetworkPolicy.
func ToContractNetworkPolicy(spec agentir.SandboxSpec) (contract.SandboxNetworkPolicy, error) {
	if spec.Network != nil && strings.TrimSpace(spec.Network.Mode) != "" {
		pol := contract.SandboxNetworkPolicy{
			Mode:                 normalizeNetworkMode(spec.Network.Mode),
			AllowedHosts:         append([]string(nil), spec.Network.AllowedHosts...),
			AllowedPorts:         append([]int(nil), spec.Network.AllowedPorts...),
			BlockPrivateNetworks: spec.Network.BlockPrivateNetworks == nil || *spec.Network.BlockPrivateNetworks,
		}
		if err := pol.Validate(); err != nil {
			return contract.SandboxNetworkPolicy{}, err
		}
		if err := validateExactHosts(pol.AllowedHosts); err != nil {
			return contract.SandboxNetworkPolicy{}, err
		}
		return pol, nil
	}
	mode := contract.SandboxNetworkNone
	if spec.NetworkPolicy != nil && strings.TrimSpace(*spec.NetworkPolicy) != "" {
		mode = normalizeNetworkMode(*spec.NetworkPolicy)
	}
	pol := contract.SandboxNetworkPolicy{Mode: mode}
	if err := pol.Validate(); err != nil {
		return contract.SandboxNetworkPolicy{}, err
	}
	return pol, nil
}

// normalizeNetworkMode maps legacy aliases ("off", "disabled", "deny", "allow", "open") into canonical modes.
func normalizeNetworkMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none", "disabled", "off", "deny":
		return contract.SandboxNetworkNone
	case "unrestricted", "allow", "open", "bridge":
		return contract.SandboxNetworkUnrestricted
	case "allowlist":
		return contract.SandboxNetworkAllowlist
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// validateExactHosts rejects wildcard patterns, URLs, paths, and ports inside AllowedHosts entries.
func validateExactHosts(hosts []string) error {
	for _, raw := range hosts {
		h := strings.TrimSpace(raw)
		if h == "" || strings.ContainsAny(h, "*/\\?@#") || strings.Contains(h, "://") {
			return fmt.Errorf("allowed_hosts entry %q must be an exact hostname or IP", raw)
		}
	}
	return nil
}

// ValidateDestination checks whether outbound traffic to (host, port) is permitted by policy.
func ValidateDestination(policy contract.SandboxNetworkPolicy, host string, port int) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	cleanHost := strings.ToLower(strings.TrimSpace(host))
	if cleanHost == "" {
		return errors.New("destination host must be non-empty")
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("destination port %d out of range", port)
	}
	switch policy.Mode {
	case contract.SandboxNetworkNone:
		return fmt.Errorf("sandbox network disabled; destination %s:%d denied", cleanHost, port)
	case contract.SandboxNetworkUnrestricted:
		return checkPrivateBlock(policy.BlockPrivateNetworks, cleanHost)
	case contract.SandboxNetworkAllowlist:
		return checkAllowlistDestination(policy, cleanHost, port)
	default:
		return fmt.Errorf("unsupported network policy mode %q", policy.Mode)
	}
}

// checkAllowlistDestination enforces exact host match, optional port allowlist, and private-network blocking.
func checkAllowlistDestination(policy contract.SandboxNetworkPolicy, host string, port int) error {
	if err := checkPrivateBlock(policy.BlockPrivateNetworks, host); err != nil {
		return err
	}
	if !hostMatchesAllowlist(host, policy.AllowedHosts) {
		return fmt.Errorf("destination host %q is not in allowed_hosts", host)
	}
	if len(policy.AllowedPorts) > 0 && !portMatchesAllowlist(port, policy.AllowedPorts) {
		return fmt.Errorf("destination port %d is not in allowed_ports", port)
	}
	return nil
}

// checkPrivateBlock denies loopback, RFC1918, link-local, unspecified, and cloud metadata destinations when enabled.
func checkPrivateBlock(block bool, host string) error {
	if !block {
		return nil
	}
	if isBlockedHostname(host) {
		return fmt.Errorf("destination host %q is blocked by block_private_networks", host)
	}
	if ip := net.ParseIP(host); ip != nil && isPrivateOrReservedIP(ip) {
		return fmt.Errorf("destination IP %q is blocked by block_private_networks", host)
	}
	return nil
}

// isBlockedHostname identifies well-known loopback and cloud instance metadata hostnames.
func isBlockedHostname(host string) bool {
	switch host {
	case "localhost", "metadata.google.internal", "metadata", "ip6-localhost":
		return true
	default:
		return strings.HasSuffix(host, ".localhost")
	}
}

// isPrivateOrReservedIP reports whether ip falls inside private, loopback, link-local, multicast, or unspecified ranges.
func isPrivateOrReservedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

// hostMatchesAllowlist performs exact case-insensitive hostname matching against allowlist.
func hostMatchesAllowlist(host string, allowlist []string) bool {
	for _, entry := range allowlist {
		if strings.ToLower(strings.TrimSpace(entry)) == host {
			return true
		}
	}
	return false
}

// portMatchesAllowlist reports whether port appears in allowlist.
func portMatchesAllowlist(port int, allowlist []int) bool {
	for _, p := range allowlist {
		if p == port {
			return true
		}
	}
	return false
}

// appendNetworkFlags translates a validated SandboxNetworkPolicy into fail-closed Docker CLI flags.
func appendNetworkFlags(args []string, pol contract.SandboxNetworkPolicy) []string {
	switch pol.Mode {
	case contract.SandboxNetworkUnrestricted:
		args = append(args, "--network", "bridge")
	case contract.SandboxNetworkAllowlist:
		// Keep container isolated until an egress proxy enforces allowlist rules; export policy metadata for the runner.
		args = append(args, "--network", "none")
		args = append(args, "--env", "HARNEST_SANDBOX_NETWORK_MODE=allowlist")
		args = append(args, "--env", "HARNEST_SANDBOX_ALLOWED_HOSTS="+strings.Join(pol.AllowedHosts, ","))
		if len(pol.AllowedPorts) > 0 {
			args = append(args, "--env", "HARNEST_SANDBOX_ALLOWED_PORTS="+joinPorts(pol.AllowedPorts))
		}
	default:
		args = append(args, "--network", "none")
	}
	if pol.BlockPrivateNetworks {
		args = append(args, "--env", "HARNEST_SANDBOX_BLOCK_PRIVATE=true")
	}
	return args
}

// joinPorts formats integer ports as a comma-separated list for container policy env vars.
func joinPorts(ports []int) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		parts = append(parts, strconv.Itoa(p))
	}
	return strings.Join(parts, ",")
}
