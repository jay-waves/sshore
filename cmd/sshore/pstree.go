package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/termui"
)

func runPstree(_ cliArguments) (int, error) {
	inv, err := collectInventory()
	writePstree(os.Stdout, inv, shellIDFromEnvironment(), termui.ColorEnabled(os.Stdout))
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func terminalTreeName(program bool, name, command string) string {
	if program && isShortTaskID(name) {
		return command
	}
	return name
}

func writePstree(out io.Writer, inv inventory, current TaskID, color bool) {
	currentRef := TaskRef{Host: localInventoryHost, ID: current}
	nodes := taskTreeNodes(inv)
	resolveTreeHosts(nodes)
	if len(nodes) == 0 {
		if len(inv.Errors) == 0 {
			fmt.Fprintln(out, "No tasks.")
		}
		return
	}
	local := treeHost{Route: localInventoryHost, Hostname: localHostname()}
	if inv.LocalHost != nil && inv.LocalHost.Hostname != "" {
		local.Hostname = inv.LocalHost.Hostname
	}
	var client treeHost
	connected := -1
	hosts := map[treeHost]bool{}
	resourcePeers := make(map[treeHost][]int)
	for i := range nodes {
		n := &nodes[i]
		if n.Host.Route == "" {
			n.Host = local
		}
		hosts[n.Host] = true
		if n.Resource && n.Host != local {
			hosts[local] = true
			resourcePeers[n.Host] = append(resourcePeers[n.Host], i)
		}
		if n.outgoing() && n.Owner == 0 {
			hosts[local] = true
		}
		if n.Ref == currentRef && currentRef.ID != 0 && n.SourceHost != "" {
			client = treeHost{Route: "\x00client", Hostname: n.SourceHost}
			hosts[client] = true
			connected = i
		}
	}
	owners := shellTreeOwners(nodes)
	if connected >= 0 {
		owners[connected] = -1
	}
	labels := treeHostLabels(hosts)
	// Each node has at most one owner. Cut a display edge at each cycle so
	// every component has a root, even when cached relationships disagree.
	marks := make([]int, len(nodes))
	for i := range nodes {
		walk := i + 1
		for p := i; p >= 0; p = owners[p] {
			if marks[p] != 0 {
				if marks[p] == walk {
					// Give the same cycle a root regardless of inventory order.
					root := p
					for member := owners[p]; member != p; member = owners[member] {
						if compareTaskRefs(nodes[member].Ref, nodes[root].Ref) < 0 {
							root = member
						}
					}
					owners[root] = -1
				}
				break
			}
			marks[p] = walk
		}
	}
	// Bucket zero holds roots; the rest hold each owner's children.
	children := make([][]int, len(nodes)+1)
	for i, owner := range owners {
		bucket := owner + 1
		children[bucket] = append(children[bucket], i)
	}
	compare := func(a, b int) int {
		return compareTaskRefs(nodes[a].Ref, nodes[b].Ref)
	}
	for _, siblings := range children {
		slices.SortStableFunc(siblings, compare)
	}

	byHost := make(map[treeHost][]int)
	for _, i := range children[0] {
		if i != connected && !(nodes[i].Resource && nodes[i].Host != local) {
			host := nodes[i].Host
			if nodes[i].outgoing() && nodes[i].Owner == 0 {
				host = local
			}
			byHost[host] = append(byHost[host], i)
		}
	}
	compareHosts := func(a, b treeHost) int {
		return cmp.Or(compareInventoryHosts(a.Route, b.Route),
			cmp.Compare(a.Hostname, b.Hostname), cmp.Compare(a.Endpoint, b.Endpoint))
	}
	if len(resourcePeers) > 0 && byHost[local] == nil {
		byHost[local] = nil
	}
	var writeChildren func([]int, string, treeHost, bool)
	writeChildren = func(siblings []int, indent string, parentHost treeHost, more bool) {
		for j, i := range siblings {
			n := nodes[i]
			prefix, nextIndent := termui.TreeBranch(color, indent, j == len(siblings)-1 && !more)
			onHost := ""
			if n.Host != parentHost {
				if n.outgoing() && parentHost == local {
					fmt.Fprintln(out, prefix+labels[n.Host])
					prefix, nextIndent = termui.TreeBranch(color, nextIndent, true)
				} else {
					onHost = labels[n.Host]
				}
			}
			fmt.Fprintln(out, prefix+shellTreeLabel(n, onHost, n.Ref == currentRef && currentRef.ID != 0, color))
			writeChildren(children[i+1], nextIndent, n.Host, false)
		}
	}
	if connected >= 0 {
		host := nodes[connected].Host
		fmt.Fprintln(out, labels[client])
		prefix, indent := termui.TreeBranch(color, "", true)
		if source := nodes[connected].Source; source != 0 {
			fmt.Fprintln(out, prefix+"shell/"+source.String())
			prefix, indent = termui.TreeBranch(color, indent, true)
		}
		fmt.Fprintln(out, prefix+labels[host])
		writeChildren([]int{connected}, indent, host, false)
	}
	for _, host := range slices.SortedFunc(maps.Keys(byHost), compareHosts) {
		fmt.Fprintln(out, labels[host])
		showPeers := host == local && len(resourcePeers) != 0
		writeChildren(byHost[host], "", host, showPeers)
		if showPeers {
			peers := slices.SortedFunc(maps.Keys(resourcePeers), compareHosts)
			for i, peer := range peers {
				prefix, indent := termui.TreeBranch(color, "", i == len(peers)-1)
				fmt.Fprintln(out, prefix+labels[peer])
				siblings := resourcePeers[peer]
				slices.SortStableFunc(siblings, compare)
				writeChildren(siblings, indent, peer, false)
			}
		}
	}
}

func shellTreeOwners(nodes []shellTreeNode) []int {
	byID := make(map[TaskRef]int, len(nodes))
	for i, n := range nodes {
		if n.Ref.ID != 0 {
			byID[n.Ref] = i
		}
	}
	owners := make([]int, len(nodes))
	for i, n := range nodes {
		owner, found := byID[TaskRef{Host: n.Ref.Host, ID: n.Owner}]
		if !found && n.outgoing() {
			// A launch edge describes the current SSH client. It carries no task ownership.
			owner, found = byID[TaskRef{Host: localInventoryHost, ID: n.Source}]
		}
		if !found || owner == i {
			owner = -1
		}
		owners[i] = owner
	}
	return owners
}

// The local registry is authoritative. For other shells, show the newest
// authenticated observation of each UID, even when two SSH aliases reach it.
func taskTreeNodes(inv inventory) []shellTreeNode {
	nodes := make([]shellTreeNode, 0, len(inv.Shells)+len(inv.Resources)+len(inv.Peers))
	visible := make(map[TaskRef]int)
	add := func(n shellTreeNode) {
		if taskHiddenFromInventory(n.State) {
			return
		}
		key := n.Ref
		if i, found := visible[key]; found {
			if !nodes[i].SeenAt.IsZero() && (n.SeenAt.IsZero() || n.SeenAt.After(nodes[i].SeenAt)) {
				nodes[i] = n
			}
			return
		}
		visible[key] = len(nodes)
		nodes = append(nodes, n)
	}
	for _, s := range inv.Shells {
		host := observedTreeHost(s)
		n := shellTreeNode{Host: host, Ref: TaskRef{Host: host.scope(), ID: s.Instance}, Source: s.SourceShell, Kind: terminalTaskKind(s.Program), Owner: s.Owner, Name: terminalTreeName(s.Program, s.Name, s.Shell), State: s.State}
		if s.Observed {
			n.SeenAt, n.ClientAttached = s.SeenAt, s.ClientAttached
		} else {
			n.SourceHost = s.SourceHost
		}
		add(n)
	}
	for _, r := range inv.Resources {
		kind, name := r.kindAndName()
		add(shellTreeNode{Kind: kind, Ref: TaskRef{Host: localInventoryHost, ID: r.UID}, Host: treeHost{Route: r.Host, Hostname: r.PeerHostname}, Resource: true, Name: name, State: taskActive})
	}
	for _, p := range inv.Peers {
		kind, name, _ := strings.Cut(p.ID, "/")
		add(shellTreeNode{Kind: kind, Ref: p.taskRef(), Host: treeHost{Route: originHostKey, Hostname: p.Manager}, Resource: true, Name: name, State: taskActive})
	}
	return nodes
}

// Keep the SSH route and endpoint in the key so equal display names do not
// merge different targets.
type treeHost struct {
	Route, Hostname, Endpoint string
}

func compareTaskRefs(a, b TaskRef) int {
	return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Host, b.Host))
}

func (host treeHost) scope() string {
	if host.Route == "" || host.Route == localInventoryHost {
		return localInventoryHost
	}
	if host.Endpoint != "" {
		return host.Endpoint
	}
	return host.Route
}

func observedTreeHost(s shellView) treeHost {
	info := s.HostInfo
	endpoint := info.Address
	if endpoint != "" {
		if info.Port != "" {
			endpoint = net.JoinHostPort(endpoint, info.Port)
		}
		if info.User != "" {
			endpoint = info.User + "@" + endpoint
		}
	}
	return treeHost{Route: s.Host, Hostname: info.Hostname, Endpoint: endpoint}
}

// A resource may know the SSH alias and hostname without recording the endpoint.
func resolveTreeHosts(nodes []shellTreeNode) {
	type routeHost struct{ route, hostname string }
	endpoints := make(map[routeHost]string)
	for _, node := range nodes {
		host := node.Host
		if host.Endpoint == "" || host.Hostname == "" {
			continue
		}
		key := routeHost{host.Route, host.Hostname}
		if endpoint, known := endpoints[key]; !known {
			endpoints[key] = host.Endpoint
		} else if endpoint != host.Endpoint {
			endpoints[key] = "" // Multiple endpoints make this route ambiguous.
		}
	}
	for i := range nodes {
		host := &nodes[i].Host
		if host.Endpoint == "" {
			host.Endpoint = endpoints[routeHost{host.Route, host.Hostname}]
		}
	}
}

func treeHostLabels(hosts map[treeHost]bool) map[treeHost]string {
	labels := make(map[treeHost]string, len(hosts))
	count := map[string]int{}
	for host := range hosts {
		name := cmp.Or(cleanText(host.Hostname), hostDisplayLabel(host.Route))
		labels[host] = name
		count[name]++
	}
	for host, name := range labels {
		if count[name] < 2 {
			continue
		}
		var detail string
		switch host.Route {
		case localInventoryHost:
			detail = "this machine"
		case "\x00client":
			detail = "client"
		case originHostKey:
			detail = "origin"
		default:
			detail = hostDisplayLabel(host.Route)
			if endpoint := cleanText(host.Endpoint); endpoint != "" && endpoint != detail {
				detail += " · " + endpoint
			}
		}
		labels[host] = name + " (" + detail + ")"
	}
	return labels
}

type shellTreeNode struct {
	Resource                      bool
	Kind, Name, State, SourceHost string
	Ref                           TaskRef
	Owner, Source                 TaskID
	Host                          treeHost
	SeenAt                        time.Time
	ClientAttached                bool
}

func (n shellTreeNode) outgoing() bool {
	return n.ClientAttached && n.State == taskActive
}

func shellTreeLabel(n shellTreeNode, onHost string, current, color bool) string {
	label := taskDisplayID(n.Ref.ID.String(), n.Name, current)
	if n.Kind != "" {
		label = cleanText(n.Kind) + "/" + label
	}
	if onHost != "" {
		label += " on " + onHost
	}

	state := cleanText(taskStateCode(n.State))
	if state == "" {
		return termui.Render(color && current, termui.Accent, label)
	}
	style := termui.Muted
	if n.State == taskUnknown {
		style = termui.Warning
	}
	return termui.Render(color && current, termui.Accent, label) + "  " +
		termui.Render(color, style, state)
}
