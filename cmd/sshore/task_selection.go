package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Kind limits the published account view to a task type.
type taskQuery struct {
	Kind, Ref        string
	UID, Parent      TaskID
	Detached, Recent bool
}

type selectedTask struct {
	detachedAt time.Time
	attachable bool
	Kind, Name string
	Ref        TaskRef
	Hosted     bool
	PID        int
	RemoteHost string // Host of a remote attach candidate without a saved direct route.
	Connection *recentConnection
	Manager    string // A visible task without a control route.
}

func (t selectedTask) instance() TaskID {
	if t.Hosted || t.Ref.Host != localInventoryHost {
		return t.Ref.ID
	}
	return 0
}

// IDs take precedence over aliases, including aliases that look like short hex
// prefixes. A live registration takes precedence over saved routes to that UID.
func matchTask(ref string, candidates []selectedTask) (selectedTask, error) {
	var idMatch, alias selectedTask
	prefix := strings.ToLower(ref)
	byID := isTaskIDPrefix(prefix)
	var ambiguousRoute, ambiguousAlias bool
	for _, target := range candidates {
		switch {
		case byID && target.Ref.ID != 0 && strings.HasPrefix(target.Ref.ID.String(), prefix):
			if idMatch.Ref.ID != 0 && idMatch.Ref.ID != target.Ref.ID {
				return selectedTask{}, usage("ambiguous task ID %s; use a longer prefix", ref)
			}
			if idMatch.Ref.ID != 0 && idMatch.Ref != target.Ref {
				return selectedTask{}, usage("task ID %s matches multiple accounts", ref)
			}
			if idMatch.Ref == target.Ref && idMatch.Connection != nil && target.Connection != nil {
				if saved, route := idMatch.Connection, target.Connection; saved != nil {
					ambiguousRoute = ambiguousRoute || saved.Host != route.Host ||
						saved.Directory != route.Directory || !slices.Equal(saved.SSH, route.SSH)
				}
				continue
			}
			idMatch = target
		case target.Name == ref:
			ambiguousAlias = ambiguousAlias || alias.Ref.ID != 0 && alias.Ref != target.Ref
			alias = target
		}
	}
	if ambiguousRoute {
		return selectedTask{}, usage("multiple saved connections for task %s", idMatch.Ref.ID)
	}
	if idMatch.Ref.ID != 0 {
		return idMatch, nil
	}
	if ambiguousAlias {
		return selectedTask{}, usage("ambiguous task name %s; use a task ID", cleanText(ref))
	}
	return alias, nil
}

// Resolve live selectors against the daemon's current inventory. The daemon
// checks the full ID again when the caller opens a stream or changes a task.
func queryRegisteredTasks(q taskQuery) ([]selectedTask, error) {
	_, record, err := accountState(time.Second)
	if err != nil {
		return nil, err
	}
	return q.readLive(record)
}

func (q taskQuery) readLive(record daemonRecord) ([]selectedTask, error) {
	inv, err := readLiveInventory(record, q.UID.String())
	if err != nil {
		return nil, err
	}
	return q.selectLive(inv)
}

func (q taskQuery) selectLive(inv inventory) ([]selectedTask, error) {
	var rows []selectedTask
	for _, shell := range inv.Shells {
		switch q.Kind {
		case "", "shell":
		case "native":
			if shell.Hosted {
				continue
			}
		case "hosted":
			if !shell.Hosted {
				continue
			}
		default:
			continue
		}
		if shell.State == taskExited {
			continue
		}
		row := selectedTask{Kind: "shell", Name: shell.Name, Ref: TaskRef{Host: localInventoryHost, ID: shell.Instance},
			Hosted: shell.Hosted, PID: shell.PID, detachedAt: shell.DetachedAt,
			attachable: shell.State == taskDetached && !shell.Stopping &&
				(shell.Owner == 0 || shell.Owner == q.Parent)}
		rows = append(rows, row)
	}
	for _, resource := range inv.Resources {
		kind, name := resource.kindAndName()
		if q.Kind == "" || q.Kind == kind {
			rows = append(rows, selectedTask{Kind: kind, Name: name, Ref: TaskRef{Host: localInventoryHost, ID: resource.UID}})
		}
	}

	// Resolve an exact ID before checking availability. A busy session never
	// turns a reference to its ID into a different session's name.
	if !q.Recent && (q.UID != 0 || q.Ref != "") {
		var row selectedTask
		uid := cmp.Or(q.UID, taskNumber(strings.ToLower(q.Ref)))
		if uid != 0 {
			for _, candidate := range rows {
				if candidate.Ref.ID == uid {
					row = candidate
					break
				}
			}
		}
		if row.Ref.ID == 0 && q.UID == 0 {
			var err error
			row, err = matchTask(q.Ref, rows)
			if err != nil {
				return nil, err
			}
		}
		if row.Ref.ID == 0 || q.Detached && !row.attachable {
			return nil, nil
		}
		return []selectedTask{row}, nil
	}
	if q.Detached || q.Recent {
		rows = slices.DeleteFunc(rows, func(row selectedTask) bool { return !row.attachable })
		slices.SortFunc(rows, func(a, b selectedTask) int {
			return cmp.Or(b.detachedAt.Compare(a.detachedAt), strings.Compare(a.Name, b.Name), cmp.Compare(a.Ref.ID, b.Ref.ID), cmp.Compare(a.Ref.Host, b.Ref.Host))
		})
		if q.Recent && len(rows) > 1 {
			rows = rows[:1]
		}
	}
	return rows, nil
}

// Selection reads the published account view. Opening or stopping the chosen UID
// is a separate authenticated operation against its manager.
func selectCLITask(parsed cliArguments) (selectedTask, error) {
	ref := parsed.task.ref
	byID := ref != ""
	if !byID {
		ref = parsed.task.name
	}
	if ref == "" {
		return selectedTask{}, nil
	}
	attach := parsed.command == "attach"
	hostedOnly := attach && currentShell().Hosted
	candidates, err := publishedCandidates(parsed.task.ref, attach, hostedOnly)
	if err != nil {
		return selectedTask{}, err
	}
	target, err := matchTask(ref, candidates)
	if err != nil {
		return selectedTask{}, err
	}
	// A name and an ID must resolve to the same unambiguous route.
	if !byID && target.Ref.ID != 0 {
		target, err = matchTask(target.Ref.ID.String(), candidates)
		if err != nil {
			return selectedTask{}, err
		}
	}
	if target.Connection != nil {
		if err := validateShellHistoryConnection(*target.Connection); err != nil {
			return selectedTask{}, err
		}
	}
	if target.Manager != "" {
		return selectedTask{}, usage("task %s is managed on %s; use an authenticated connection to that account", ref, cleanText(target.Manager))
	}
	if target.Ref.ID == 0 {
		if byID && attach {
			return selectedTask{}, usage("unknown shell ID %s; refresh with ssho list", ref)
		}
		if byID {
			return selectedTask{}, usage("unknown task %s; refresh with ssho list", ref)
		}
		if !attach {
			return selectedTask{}, usage("unknown task %s; use kill HOST --all for a remote account", cleanText(ref))
		}
	}
	return target, nil
}

func publishedCandidates(id string, attach, hostedOnly bool) ([]selectedTask, error) {
	root, record, err := accountState(time.Second)
	if err != nil {
		return nil, err
	}
	inv, err := readLiveInventory(record, id)
	if err != nil {
		return nil, err
	}
	var candidates []selectedTask
	for _, s := range inv.Shells {
		if taskHiddenFromInventory(s.State) || hostedOnly && !s.Hosted {
			continue
		}
		t := selectedTask{Kind: "shell", Name: s.Name, Ref: TaskRef{Host: localInventoryHost, ID: s.Instance}, Hosted: s.Hosted}
		candidates = append(candidates, t)
	}
	if !attach {
		for _, r := range inv.Resources {
			kind, name := r.kindAndName()
			candidates = append(candidates, selectedTask{Kind: kind, Name: name, Ref: TaskRef{Host: localInventoryHost, ID: r.UID}})
		}
	}
	if hostedOnly {
		return candidates, nil
	}
	observed, err := accountParticipation(root)
	if err != nil {
		return nil, err
	}
	known := make(map[TaskRef]bool)
	for _, t := range candidates {
		known[t.Ref] = true
	}
	var advisory []selectedTask
	for _, s := range observed {
		ref := TaskRef{Host: observedTaskHost(shellView{Host: s.Host, HostInfo: s.HostInfo}).identity(), ID: s.Instance}
		if known[ref] {
			continue
		}
		t := selectedTask{Kind: "shell", Name: s.Name, Ref: ref}
		if route := s.Route; route != nil && s.Owner == 0 {
			t.Connection = &recentConnection{Host: s.Host, Instance: s.Instance, Session: s.Name, Directory: route.Directory, SSH: route.SSH}
			candidates = append(candidates, t)
			continue
		}
		if attach {
			t.RemoteHost = s.Host
		} else {
			t.Manager = s.Host
		}
		advisory = append(advisory, t)
	}
	for _, t := range candidates {
		known[t.Ref] = true
	}
	if !attach && id != "" {
		for _, p := range inv.Peers {
			if p.Manager != "" {
				advisory = append(advisory, selectedTask{Kind: peerKind(p.ID), Ref: p.taskRef(), Manager: p.Manager})
			}
		}
	}
	for _, t := range advisory {
		if !known[t.Ref] {
			candidates = append(candidates, t)
		}
	}
	return candidates, nil
}

func attachmentChoices(candidates []selectedTask) ([]sessionTarget, error) {
	if len(candidates) > 128 {
		return nil, fmt.Errorf("too many shells to list; specify a name or ID")
	}
	targets := make([]sessionTarget, 0, len(candidates))
	for _, t := range candidates {
		targets = append(targets, sessionTarget{Name: t.Name, Instance: t.Ref.ID, Hosted: t.Hosted})
	}
	return targets, nil
}

func (s *shellTask) sessionTargets(request message) message {
	reply := message{Type: "session_targets", Action: request.Action, Name: s.taskName()}
	list := strings.HasPrefix(request.Action, consoleTargetLookup)
	parentLookup := strings.HasPrefix(request.Action, consoleParentLookup)
	if list {
		reply.Directory = s.session.WorkingDirectory()
	}
	query := taskQuery{Kind: "shell", Parent: s.Instance, Ref: request.Name, Detached: !parentLookup}
	if s.Hosted && !request.NativeTargets {
		query.Kind = "hosted"
	}
	query.Recent = query.Ref == "" && query.Detached && !list
	rows, err := queryRegisteredTasks(query)
	if err == nil {
		reply.Targets, err = attachmentChoices(rows)
	}
	if err == nil && query.Detached && query.Ref != "" && len(reply.Targets) == 0 {
		err = missingAttachTarget(query.Ref)
	}
	if err != nil {
		reply.Error = err.Error()
	}
	return reply
}

func missingAttachTarget(ref string) error {
	return fmt.Errorf("no detached child or idle root matches %q on this host", cleanText(ref))
}
