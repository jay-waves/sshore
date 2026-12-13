package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/jay-waves/sshore/internal/termui"
)

func runPstree(_ cliArguments) (int, error) {
	inv, err := collectInventory(false)
	writePstree(os.Stdout, inv, shellIDFromEnvironment(), termui.ColorEnabled(os.Stdout))
	if err != nil {
		return 1, err
	}
	return 0, nil
}

type shellTreeNode struct {
	label    string
	parent   *shellTreeNode
	children []*shellTreeNode
}

func writePstree(out io.Writer, inv inventory, current TaskID, color bool) {
	shells := slices.Clone(inv.Shells)
	slices.SortStableFunc(shells, func(a, b shellView) int {
		return cmp.Or(compareInventoryHosts(a.taskRef().Host, b.taskRef().Host), cmp.Compare(a.Instance, b.Instance))
	})
	nodes := make(map[TaskRef]*shellTreeNode)
	for _, shell := range shells {
		ref := shell.taskRef()
		if shell.Instance == 0 || taskHiddenFromInventory(shell.State) || nodes[ref] != nil {
			continue
		}
		label := terminalTaskKind(shell.Program) + "/" + taskDisplayID(ref.ID.String(), shell.Name, ref.Host == localInventoryHost && ref.ID == current)
		if state := taskStateCode(shell.State); state != "" {
			label += "  " + cleanText(state)
		}
		nodes[ref] = &shellTreeNode{label: label}
	}
	if len(nodes) == 0 {
		if len(inv.Errors) == 0 {
			fmt.Fprintln(out, "No shells.")
		}
		return
	}

	root := &shellTreeNode{label: cmp.Or(cleanText(localHostname()), "local")}
	if inv.LocalHost != nil && inv.LocalHost.Hostname != "" {
		root.label = cleanText(inv.LocalHost.Hostname)
	}
	hosts := make(map[string]*shellTreeNode)
	var client *shellTreeNode
	remoteHost := &shellTreeNode{label: root.label}
	for _, shell := range shells {
		ref := shell.taskRef()
		node := nodes[ref]
		if node == nil || node.parent != nil || taskHiddenFromInventory(shell.State) {
			continue
		}
		parent := nodes[TaskRef{Host: ref.Host, ID: shell.Owner}]
		// Show the current incoming SSH session from the client's host.
		if ref.Host == localInventoryHost && ref.ID == current {
			if source := cleanText(shell.SourceHost); source != "" {
				client = &shellTreeNode{label: source, children: []*shellTreeNode{remoteHost}}
				parent = remoteHost
			}
		}
		// Cached observations can disagree. Drop the edge that closes a cycle.
		for ancestor := parent; ancestor != nil; ancestor = ancestor.parent {
			if ancestor == node {
				parent = nil
				break
			}
		}
		if parent == nil {
			parent = root
			if ref.Host != localInventoryHost {
				key := ref.Host
				host := hosts[key]
				if host == nil {
					host = &shellTreeNode{label: hostDisplayLabel(shell.Host), parent: parent}
					hosts[key] = host
					parent.children = append(parent.children, host)
				}
				parent = host
			}
		}
		node.parent = parent
		parent.children = append(parent.children, node)
	}

	var render func(*shellTreeNode, string)
	render = func(parent *shellTreeNode, indent string) {
		for i, child := range parent.children {
			prefix, next := termui.TreeBranch(color, indent, i == len(parent.children)-1)
			fmt.Fprintln(out, prefix+child.label)
			render(child, next)
		}
	}
	if client != nil {
		fmt.Fprintln(out, client.label)
		render(client, "")
	}
	if len(root.children) != 0 {
		fmt.Fprintln(out, root.label)
		render(root, "")
	}
}
