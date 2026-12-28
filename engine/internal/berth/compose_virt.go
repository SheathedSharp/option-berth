package berth

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// VirtualizeOptions controls pure AST transformation of a Docker Compose
// specification into an isolated, repo-immutable Berth compose file under
// `$BERTH_HOME/berths/<wt_id>/compose.berth.yml`.
type VirtualizeOptions struct {
	WorktreeID        string
	RepoRoot          string
	ProjectName       string
	NodeModes         map[string]NodeMode // per-service mode (isolate|branch|borrow|ephemeral)
	PortRemap         map[int]int         // original host port -> allocated free host port
	UsedSubnets       []string            // existing Docker IPAM CIDRs to avoid overlapping
	BorrowedEndpoints map[string]int      // borrowed service name -> parent worktree live host port
	BorrowedOrigPorts map[string]int      // borrowed service name -> original container/host port
	VolumeMap         map[string]string   // original named volume -> isolated/cloned volume name
	ShieldRedirects   map[string]string   // tracked host path -> CoW shield host path
}

// VirtualizeResult carries the rendered YAML and exact mappings applied.
type VirtualizeResult struct {
	ProjectName     string            `json:"project_name"`
	YAMLBytes       []byte            `json:"-"`
	ActiveNodes     []string          `json:"active_nodes"`
	BorrowedNodes   []string          `json:"borrowed_nodes,omitempty"`
	RemappedPorts   map[int]int       `json:"remapped_ports,omitempty"`
	RemappedSubnets map[string]string `json:"remapped_subnets,omitempty"`
	StrippedNames   []string          `json:"stripped_container_names,omitempty"`
	IsolatedVols    map[string]string `json:"isolated_volumes,omitempty"`
	ShieldedPaths   map[string]string `json:"shielded_paths,omitempty"`
}

// VirtualizeCompose transforms a resolved `docker compose config --format json`
// document (or YAML fallback) into an isolated, self-contained Compose file
// that never collides on container_name, ports, networks, or volumes and never
// modifies any tracked repository file.
func VirtualizeCompose(rawConfig []byte, opts VirtualizeOptions) (VirtualizeResult, error) {
	var doc map[string]any
	if err := json.Unmarshal(rawConfig, &doc); err != nil {
		// Fallback for raw YAML input when docker CLI was unavailable.
		if yErr := yaml.Unmarshal(rawConfig, &doc); yErr != nil {
			return VirtualizeResult{}, fmt.Errorf("parse compose spec: %w", err)
		}
	}
	if doc == nil {
		return VirtualizeResult{}, fmt.Errorf("empty compose spec")
	}
	rawServices, ok := doc["services"].(map[string]any)
	if !ok || len(rawServices) == 0 {
		return VirtualizeResult{}, fmt.Errorf("compose spec has no services")
	}

	project := strings.TrimSpace(opts.ProjectName)
	if project == "" {
		project = "berth-" + strings.TrimSpace(opts.WorktreeID)
	}
	// Remove top-level `name` so `-p berth-<wt_id>` always controls project isolation.
	delete(doc, "name")

	res := VirtualizeResult{
		ProjectName:     project,
		RemappedPorts:   map[int]int{},
		RemappedSubnets: map[string]string{},
		IsolatedVols:    map[string]string{},
		ShieldedPaths:   map[string]string{},
	}

	// Identify borrowed services that will be dropped from this berth's stack
	// and wired to the parent worktree's live host ports instead.
	borrowedSet := map[string]bool{}
	for name := range rawServices {
		if opts.NodeModes[name] == ModeBorrow {
			borrowedSet[name] = true
			res.BorrowedNodes = append(res.BorrowedNodes, name)
		}
	}
	sort.Strings(res.BorrowedNodes)
	for name := range borrowedSet {
		delete(rawServices, name)
	}

	// Build named volume remapping table for all top-level volumes.
	topVols, _ := doc["volumes"].(map[string]any)
	volMap := map[string]string{}
	for k, v := range opts.VolumeMap {
		volMap[k] = v
	}
	if len(topVols) > 0 {
		newTopVols := make(map[string]any, len(topVols))
		for volKey, volDef := range topVols {
			isoName, ok := volMap[volKey]
			if !ok {
				isoName = fmt.Sprintf("%s_%s", sanitizeComposeIdent(project), sanitizeComposeIdent(volKey))
				volMap[volKey] = isoName
			}
			// Preserve external/driver metadata while isolating the actual volume name.
			defMap := map[string]any{}
			if m, ok := volDef.(map[string]any); ok {
				for dk, dv := range m {
					defMap[dk] = dv
				}
			}
			// Pin explicit isolated Docker volume name so two worktrees never share a volume.
			defMap["name"] = isoName
			delete(defMap, "external")
			newTopVols[volKey] = defMap
			res.IsolatedVols[volKey] = isoName
		}
		doc["volumes"] = newTopVols
	}

	// Isolate top-level network names per berth and remap overlapping IPAM
	// static subnets (plus gateways / static IPs / env CIDR references) so
	// parallel worktrees never fail with "Pool overlaps with other one".
	subnetRemaps := virtualizeNetworks(doc, project, opts.UsedSubnets, res.RemappedSubnets)

	// Transform each remaining active service deterministically.
	svcNames := make([]string, 0, len(rawServices))
	for name := range rawServices {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)

	for _, name := range svcNames {
		svcMap, ok := rawServices[name].(map[string]any)
		if !ok {
			continue
		}
		res.ActiveNodes = append(res.ActiveNodes, name)

		// 1. Strip hardcoded `container_name` so parallel checkouts never collide.
		if cname, hasCName := svcMap["container_name"].(string); hasCName && strings.TrimSpace(cname) != "" {
			res.StrippedNames = append(res.StrippedNames, name+":"+strings.TrimSpace(cname))
			delete(svcMap, "container_name")
		}

		// 2. Remove borrowed services from `depends_on` so Compose does not fail on missing service.
		if len(borrowedSet) > 0 {
			pruneDependsOn(svcMap, borrowedSet)
			injectExtraHosts(svcMap, res.BorrowedNodes)
		}

		// 3. Remap conflicting published host ports cleanly.
		if len(opts.PortRemap) > 0 {
			remapServicePorts(svcMap, opts.PortRemap, res.RemappedPorts)
		}

		// 4. Rewrite static container ipv4_address inside remapped subnets.
		ipReplacements := map[string]string{}
		if len(subnetRemaps) > 0 {
			rewriteServiceStaticIPs(svcMap, subnetRemaps, ipReplacements)
		}

		// 5. Cascade port remaps, subnet/IP remaps & borrowed service URLs into service `environment`.
		rewriteServiceEnvironment(svcMap, opts.PortRemap, opts.BorrowedEndpoints, opts.BorrowedOrigPorts, res.RemappedSubnets, ipReplacements)

		// 6. Redirect bind mounts touching Git-tracked shielded DB paths to CoW copies.
		if len(opts.ShieldRedirects) > 0 {
			redirectServiceBindMounts(svcMap, opts.RepoRoot, opts.ShieldRedirects, res.ShieldedPaths)
		}
		// Ensure relative bind mounts stay anchored when raw YAML fallback was used.
		anchorRelativePaths(svcMap, opts.RepoRoot)
	}

	outBytes, err := yaml.Marshal(doc)
	if err != nil {
		return VirtualizeResult{}, fmt.Errorf("marshal virtualized compose yaml: %w", err)
	}
	res.YAMLBytes = outBytes
	if len(res.RemappedPorts) == 0 {
		res.RemappedPorts = nil
	}
	if len(res.RemappedSubnets) == 0 {
		res.RemappedSubnets = nil
	}
	if len(res.IsolatedVols) == 0 {
		res.IsolatedVols = nil
	}
	if len(res.ShieldedPaths) == 0 {
		res.ShieldedPaths = nil
	}
	return res, nil
}

// WriteVirtualizedCompose writes the materialized compose YAML under
// `$BERTH_HOME/berths/<wt_id>/compose.berth.yml` (0600) and returns its path.
func WriteVirtualizedCompose(berthDir string, yamlBytes []byte) (string, error) {
	if err := os.MkdirAll(berthDir, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(berthDir, "compose.berth.yml")
	if err := os.WriteFile(target, yamlBytes, 0o600); err != nil {
		return "", err
	}
	return target, nil
}

func pruneDependsOn(svc map[string]any, borrowed map[string]bool) {
	raw, exists := svc["depends_on"]
	if !exists || raw == nil {
		return
	}
	switch d := raw.(type) {
	case map[string]any:
		for k := range borrowed {
			delete(d, k)
		}
		if len(d) == 0 {
			delete(svc, "depends_on")
		}
	case []any:
		kept := make([]any, 0, len(d))
		for _, item := range d {
			if s, ok := item.(string); ok && borrowed[strings.TrimSpace(s)] {
				continue
			}
			kept = append(kept, item)
		}
		if len(kept) == 0 {
			delete(svc, "depends_on")
		} else {
			svc["depends_on"] = kept
		}
	}
}

func injectExtraHosts(svc map[string]any, borrowed []string) {
	existing := map[string]bool{}
	var list []string
	switch eh := svc["extra_hosts"].(type) {
	case []any:
		for _, item := range eh {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				list = append(list, s)
				existing[s] = true
			}
		}
	case map[string]any:
		for k, v := range eh {
			entry := fmt.Sprintf("%s:%v", k, v)
			list = append(list, entry)
			existing[entry] = true
		}
	}
	addHost := func(host string) {
		entry := host + ":host-gateway"
		if !existing[entry] {
			list = append(list, entry)
			existing[entry] = true
		}
	}
	addHost("host.docker.internal")
	for _, b := range borrowed {
		addHost(b)
	}
	svc["extra_hosts"] = list
}

func remapServicePorts(svc map[string]any, remap map[int]int, applied map[int]int) {
	rawPorts, ok := svc["ports"].([]any)
	if !ok || len(rawPorts) == 0 {
		return
	}
	for i, item := range rawPorts {
		switch p := item.(type) {
		case map[string]any:
			oldPort := parsePublishedPort(p["published"])
			if newPort, changed := remap[oldPort]; changed && newPort > 0 {
				p["published"] = strconv.Itoa(newPort)
				applied[oldPort] = newPort
			}
		case string:
			rawPorts[i] = rewritePortStringSpec(p, remap, applied)
		}
	}
}

func rewritePortStringSpec(spec string, remap map[int]int, applied map[int]int) string {
	trimmed := strings.TrimSpace(spec)
	proto := ""
	if base, p, ok := strings.Cut(trimmed, "/"); ok {
		trimmed = base
		proto = "/" + p
	}
	parts := strings.Split(trimmed, ":")
	if len(parts) < 2 {
		return spec
	}
	hostIdx := len(parts) - 2
	oldPort := parsePublishedPort(parts[hostIdx])
	if newPort, changed := remap[oldPort]; changed && newPort > 0 {
		parts[hostIdx] = strconv.Itoa(newPort)
		applied[oldPort] = newPort
		return strings.Join(parts, ":") + proto
	}
	return spec
}

func rewriteServiceEnvironment(
	svc map[string]any,
	portRemap map[int]int,
	borrowedEndpoints map[string]int,
	borrowedOrigPorts map[string]int,
	subnetRemap map[string]string,
	ipReplacements map[string]string,
) {
	if len(portRemap) == 0 && len(borrowedEndpoints) == 0 && len(subnetRemap) == 0 && len(ipReplacements) == 0 {
		return
	}
	rewriteVal := func(k, v string) string {
		updated := v
		// 1. Rewrite localhost/127.0.0.1 URL references for remapped host ports.
		for oldP, newP := range portRemap {
			if oldP <= 0 || newP <= 0 || oldP == newP {
				continue
			}
			oldStr := strconv.Itoa(oldP)
			newStr := strconv.Itoa(newP)
			updated = strings.ReplaceAll(updated, "localhost:"+oldStr, "localhost:"+newStr)
			updated = strings.ReplaceAll(updated, "127.0.0.1:"+oldStr, "127.0.0.1:"+newStr)
		}
		// 2. Rewrite remapped Docker IPAM subnets and shifted static container IPs.
		for oldCIDR, newCIDR := range subnetRemap {
			if oldCIDR != "" && newCIDR != "" && oldCIDR != newCIDR {
				updated = strings.ReplaceAll(updated, oldCIDR, newCIDR)
			}
		}
		for oldIP, newIP := range ipReplacements {
			if oldIP != "" && newIP != "" && oldIP != newIP {
				updated = strings.ReplaceAll(updated, oldIP, newIP)
			}
		}
		// 3. Rewrite borrowed service references (`<svc>:<origPort>` -> `host.docker.internal:<parentPort>`).
		for bSvc, parentPort := range borrowedEndpoints {
			if parentPort <= 0 {
				continue
			}
			origPort := borrowedOrigPorts[bSvc]
			if origPort > 0 {
				from := fmt.Sprintf("%s:%d", bSvc, origPort)
				to := fmt.Sprintf("host.docker.internal:%d", parentPort)
				updated = strings.ReplaceAll(updated, from, to)
			}
			// Also handle plain host env vars like `DB_HOST=db` or `REDIS_HOST=redis`.
			upperKey := strings.ToUpper(k)
			if strings.HasSuffix(upperKey, "_HOST") && strings.TrimSpace(updated) == bSvc {
				updated = "host.docker.internal"
			}
			if origPort > 0 && strings.HasSuffix(upperKey, "_PORT") && strings.TrimSpace(updated) == strconv.Itoa(origPort) {
				updated = strconv.Itoa(parentPort)
			}
		}
		return updated
	}

	switch env := svc["environment"].(type) {
	case map[string]any:
		for k, rawV := range env {
			if rawV == nil {
				continue
			}
			if s, ok := rawV.(string); ok {
				env[k] = rewriteVal(k, s)
			}
		}
	case []any:
		for i, item := range env {
			s, ok := item.(string)
			if !ok {
				continue
			}
			if k, v, hasEq := strings.Cut(s, "="); hasEq {
				env[i] = k + "=" + rewriteVal(k, v)
			}
		}
	}
}

func redirectServiceBindMounts(svc map[string]any, repoRoot string, redirects map[string]string, applied map[string]string) {
	rawVols, ok := svc["volumes"].([]any)
	if !ok || len(rawVols) == 0 {
		return
	}
	for i, item := range rawVols {
		switch v := item.(type) {
		case map[string]any:
			if v["type"] != "bind" {
				continue
			}
			src, _ := v["source"].(string)
			if dst, ok := matchShieldRedirect(src, repoRoot, redirects); ok {
				v["source"] = dst
				applied[src] = dst
			}
		case string:
			parts := strings.Split(v, ":")
			if len(parts) < 2 {
				continue
			}
			if dst, ok := matchShieldRedirect(parts[0], repoRoot, redirects); ok {
				parts[0] = dst
				rawVols[i] = strings.Join(parts, ":")
				applied[parts[0]] = dst
			}
		}
	}
}

func matchShieldRedirect(rawSrc, repoRoot string, redirects map[string]string) (string, bool) {
	src := strings.TrimSpace(rawSrc)
	if src == "" {
		return "", false
	}
	if !filepath.IsAbs(src) && repoRoot != "" {
		src = filepath.Clean(filepath.Join(repoRoot, src))
	} else {
		src = filepath.Clean(src)
	}
	if dst, ok := redirects[src]; ok {
		return dst, true
	}
	return "", false
}

func anchorRelativePaths(svc map[string]any, repoRoot string) {
	if strings.TrimSpace(repoRoot) == "" {
		return
	}
	switch b := svc["build"].(type) {
	case string:
		if b != "" && !filepath.IsAbs(b) {
			svc["build"] = filepath.Clean(filepath.Join(repoRoot, b))
		}
	case map[string]any:
		if c, ok := b["context"].(string); ok && c != "" && !filepath.IsAbs(c) {
			b["context"] = filepath.Clean(filepath.Join(repoRoot, c))
		}
	}
	if vols, ok := svc["volumes"].([]any); ok {
		for i, item := range vols {
			s, ok := item.(string)
			if !ok {
				continue
			}
			parts := strings.Split(s, ":")
			if len(parts) >= 2 && (strings.HasPrefix(parts[0], "./") || strings.HasPrefix(parts[0], "../") || parts[0] == ".") {
				parts[0] = filepath.Clean(filepath.Join(repoRoot, parts[0]))
				vols[i] = strings.Join(parts, ":")
			}
		}
	}
}

type subnetRemapPair struct {
	oldPrefix netip.Prefix
	newPrefix netip.Prefix
}

func virtualizeNetworks(doc map[string]any, project string, usedSubnets []string, remappedOut map[string]string) []subnetRemapPair {
	topNets, ok := doc["networks"].(map[string]any)
	if !ok || len(topNets) == 0 {
		return nil
	}
	var used []netip.Prefix
	for _, raw := range usedSubnets {
		if p, err := netip.ParsePrefix(strings.TrimSpace(raw)); err == nil && p.Addr().Is4() {
			used = append(used, p.Masked())
		}
	}

	netKeys := make([]string, 0, len(topNets))
	for k := range topNets {
		netKeys = append(netKeys, k)
	}
	sort.Strings(netKeys)

	var remaps []subnetRemapPair
	for _, key := range netKeys {
		var netMap map[string]any
		switch existing := topNets[key].(type) {
		case map[string]any:
			netMap = existing
		case nil:
			netMap = map[string]any{}
			topNets[key] = netMap
		default:
			continue
		}
		if isExternalComposeResource(netMap) {
			continue
		}
		netMap["name"] = fmt.Sprintf("%s_%s", sanitizeComposeIdent(project), sanitizeComposeIdent(key))

		ipam, ok := netMap["ipam"].(map[string]any)
		if !ok || ipam == nil {
			continue
		}
		configs, ok := ipam["config"].([]any)
		if !ok || len(configs) == 0 {
			continue
		}
		for _, item := range configs {
			cfg, ok := item.(map[string]any)
			if !ok {
				continue
			}
			rawSub, _ := cfg["subnet"].(string)
			rawSub = strings.TrimSpace(rawSub)
			if rawSub == "" {
				continue
			}
			oldPref, err := netip.ParsePrefix(rawSub)
			if err != nil || !oldPref.Addr().Is4() {
				continue
			}
			oldPref = oldPref.Masked()
			if !overlapsAnyPrefix(oldPref, used) {
				used = append(used, oldPref)
				continue
			}
			newPref, found := allocateNonOverlappingSubnet(oldPref.Bits(), used)
			if !found {
				continue
			}
			used = append(used, newPref)
			cfg["subnet"] = newPref.String()
			if gwStr, ok := cfg["gateway"].(string); ok && strings.TrimSpace(gwStr) != "" {
				if shifted, ok := shiftIPAcrossPrefix(gwStr, oldPref, newPref); ok {
					cfg["gateway"] = shifted
				} else {
					delete(cfg, "gateway")
				}
			}
			// Drop stale ip_range tied to the old CIDR so Docker computes it inside newPref.
			delete(cfg, "ip_range")
			remappedOut[oldPref.String()] = newPref.String()
			remaps = append(remaps, subnetRemapPair{oldPrefix: oldPref, newPrefix: newPref})
		}
	}
	return remaps
}

func isExternalComposeResource(m map[string]any) bool {
	ext, exists := m["external"]
	if !exists || ext == nil {
		return false
	}
	switch v := ext.(type) {
	case bool:
		return v
	case map[string]any:
		return len(v) > 0
	default:
		return false
	}
}

func overlapsAnyPrefix(cand netip.Prefix, used []netip.Prefix) bool {
	for _, u := range used {
		if cand.Overlaps(u) {
			return true
		}
	}
	return false
}

func allocateNonOverlappingSubnet(bits int, used []netip.Prefix) (netip.Prefix, bool) {
	if bits < 16 || bits > 30 {
		bits = 24
	}
	step := uint32(1) << uint(32-bits)
	// Scan 10.200.0.0 .. 10.250.255.255 aligned to prefix size.
	start := binary.BigEndian.Uint32([]byte{10, 200, 0, 0})
	end := binary.BigEndian.Uint32([]byte{10, 250, 255, 255})
	for cur := start; cur <= end; {
		var octets [4]byte
		binary.BigEndian.PutUint32(octets[:], cur)
		cand := netip.PrefixFrom(netip.AddrFrom4(octets), bits).Masked()
		if !overlapsAnyPrefix(cand, used) {
			return cand, true
		}
		if end-cur < step {
			break
		}
		cur += step
	}
	return netip.Prefix{}, false
}

func shiftIPAcrossPrefix(rawIP string, oldPref, newPref netip.Prefix) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil || !addr.Is4() || !oldPref.Contains(addr) {
		return "", false
	}
	oldBase := oldPref.Masked().Addr().As4()
	newBase := newPref.Masked().Addr().As4()
	ipBytes := addr.As4()
	offset := binary.BigEndian.Uint32(ipBytes[:]) - binary.BigEndian.Uint32(oldBase[:])
	shifted := binary.BigEndian.Uint32(newBase[:]) + offset
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], shifted)
	res := netip.AddrFrom4(out)
	if !newPref.Contains(res) {
		return "", false
	}
	return res.String(), true
}

func rewriteServiceStaticIPs(svc map[string]any, remaps []subnetRemapPair, replacements map[string]string) {
	nets, ok := svc["networks"].(map[string]any)
	if !ok || len(nets) == 0 {
		return
	}
	for _, rawCfg := range nets {
		cfg, ok := rawCfg.(map[string]any)
		if !ok || cfg == nil {
			continue
		}
		ipStr, ok := cfg["ipv4_address"].(string)
		if !ok || strings.TrimSpace(ipStr) == "" {
			continue
		}
		for _, pair := range remaps {
			if shifted, ok := shiftIPAcrossPrefix(ipStr, pair.oldPrefix, pair.newPrefix); ok {
				cfg["ipv4_address"] = shifted
				replacements[strings.TrimSpace(ipStr)] = shifted
				break
			}
		}
	}
}

func sanitizeComposeIdent(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return "berth"
	}
	return out
}
