package config

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Validate checks the semantic (layer-2) rules a syntactically well-formed
// Config must satisfy. All violations are aggregated and returned together
// via errors.Join, so callers (and tests) can assert on individual
// substrings of the combined error.
func (c *Config) Validate() error {
	var errs []error

	for name, agent := range c.Agents {
		if !slices.Contains(KnownHarnesses, agent.Harness) {
			errs = append(errs, fmt.Errorf("agent %q: unknown harness %q (known: %s)", name, agent.Harness, strings.Join(KnownHarnesses, ", ")))
		}
	}

	startValid := false
	if c.Start == "" {
		errs = append(errs, errors.New("start: must not be empty"))
	} else if _, ok := c.Agents[c.Start]; !ok {
		errs = append(errs, fmt.Errorf("start: undefined agent %q", c.Start))
	} else {
		startValid = true
	}

	seen := make(map[[2]string]bool, len(c.Edges))
	fanoutOwner := make(map[string]int, len(c.Edges))
	for i, edge := range c.Edges {
		if edge.From != "*" {
			if _, ok := c.Agents[edge.From]; !ok {
				errs = append(errs, fmt.Errorf("edge[%d]: undefined from agent %q", i, edge.From))
			}
		}
		if edge.To != "human" {
			if _, ok := c.Agents[edge.To]; !ok {
				errs = append(errs, fmt.Errorf("edge[%d]: undefined to agent %q", i, edge.To))
			}
		}

		key := [2]string{edge.From, edge.On}
		if seen[key] {
			errs = append(errs, fmt.Errorf("edge[%d]: duplicate (from, on) pair (from=%q, on=%q)", i, edge.From, edge.On))
		}
		seen[key] = true

		if edge.Wait != "" && edge.Signal != "" {
			errs = append(errs, fmt.Errorf("edge[%d]: wait and signal are mutually exclusive", i))
		}
		if edge.Wait != "" {
			if d, err := time.ParseDuration(edge.Wait); err != nil {
				errs = append(errs, fmt.Errorf("edge[%d]: wait: invalid duration %q: %w", i, edge.Wait, err))
			} else if d <= 0 {
				errs = append(errs, fmt.Errorf("edge[%d]: wait: must be > 0, got %q", i, edge.Wait))
			}
		}
		if edge.Signal != "" {
			if edge.Signal == ReservedSignalName {
				errs = append(errs, fmt.Errorf("edge[%d]: signal: %q is reserved for human answers", i, ReservedSignalName))
			}
			if edge.To == "human" {
				errs = append(errs, fmt.Errorf("edge[%d]: signal edges must not have to: \"human\"", i))
			}
		}

		if len(edge.Fanout) > 0 {
			errs = append(errs, validateFanoutEdge(c, i, edge, fanoutOwner)...)
		}
	}

	branchAgents := fanoutBranchAgents(c)
	if len(branchAgents) > 0 {
		errs = append(errs, validateFanoutBranchAgents(c, branchAgents)...)
	}

	if d, err := time.ParseDuration(c.Budgets.NeedInfoTimeout); err != nil {
		errs = append(errs, fmt.Errorf("budgets.need_info_timeout: invalid duration %q: %w", c.Budgets.NeedInfoTimeout, err))
	} else if d <= 0 {
		errs = append(errs, fmt.Errorf("budgets.need_info_timeout: must be > 0, got %q", c.Budgets.NeedInfoTimeout))
	}

	hasSignalEdge := slices.ContainsFunc(c.Edges, func(e Edge) bool { return e.Signal != "" })
	if hasSignalEdge && c.Budgets.SignalTimeout == "" {
		errs = append(errs, errors.New("budgets.signal_timeout: required because at least one edge sets signal"))
	}
	if c.Budgets.SignalTimeout != "" {
		if d, err := time.ParseDuration(c.Budgets.SignalTimeout); err != nil {
			errs = append(errs, fmt.Errorf("budgets.signal_timeout: invalid duration %q: %w", c.Budgets.SignalTimeout, err))
		} else if d <= 0 {
			errs = append(errs, fmt.Errorf("budgets.signal_timeout: must be > 0, got %q", c.Budgets.SignalTimeout))
		}
	}

	// cost_max_usd is optional: 0 (absent, or a struct-literal Budgets{})
	// means the cost budget is disabled, so only a negative limit is a
	// violation here. Layer-1 is stricter — it rejects a written 0 — because
	// "disabled" is expressed by omitting the key, not by writing zero.
	if c.Budgets.CostMaxUSD < 0 {
		errs = append(errs, fmt.Errorf("budgets.cost_max_usd: must be > 0 when set, got %v", c.Budgets.CostMaxUSD))
	}

	if startValid {
		reachable := reachableAgents(c)

		var unreachable []string
		for name := range c.Agents {
			if !reachable[name] {
				unreachable = append(unreachable, name)
			}
		}
		if len(unreachable) > 0 {
			sort.Strings(unreachable)
			errs = append(errs, fmt.Errorf("unreachable agents: %s", strings.Join(unreachable, ", ")))
		}

		if !terminalReachable(c, reachable, branchAgents) {
			errs = append(errs, fmt.Errorf("no terminal state reachable: every reachable agent covers all statuses %s", strings.Join(KnownStatuses, ", ")))
		}
	}

	return errors.Join(errs...)
}

// reachableAgents performs a BFS from c.Start over c.Edges. An edge whose To
// is "human" re-runs its From agent and reaches no new agent. A wildcard
// edge (From == "*") applies to every agent, so its To is reachable as soon
// as any agent is reachable. A fan-out edge additionally makes every agent
// named in its Fanout reachable, alongside its To (the join agent) — without
// this, every fan-out config would trip the "unreachable agents" check
// below, since the leaf rule (validateFanoutBranchAgents) forbids any edge
// from targeting a branch agent via To.
func reachableAgents(c *Config) map[string]bool {
	edgesFrom := make(map[string][]Edge, len(c.Agents))
	for _, edge := range c.Edges {
		edgesFrom[edge.From] = append(edgesFrom[edge.From], edge)
	}

	visited := map[string]bool{c.Start: true}
	queue := []string{c.Start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		candidates := edgesFrom[cur]
		if cur != "*" {
			candidates = append(candidates, edgesFrom["*"]...)
		}
		for _, edge := range candidates {
			if edge.To != "human" && !visited[edge.To] {
				visited[edge.To] = true
				queue = append(queue, edge.To)
			}
			for _, m := range edge.Fanout {
				if !visited[m] {
					visited[m] = true
					queue = append(queue, m)
				}
			}
		}
	}
	return visited
}

// terminalReachable reports whether at least one reachable, non-branch agent
// leaves at least one of KnownStatuses uncovered by an edge (exact or
// wildcard). If every such agent covers all five statuses, no status can
// ever terminate the run and terminalReachable returns false.
//
// Branch agents are skipped: their statuses are never edge-resolved (the
// leaf rule guarantees no edge has From == a branch agent), so a branch
// agent with no outgoing edges would otherwise trivially satisfy "some
// status is uncovered" without the run ever being able to terminate through
// it — letting an otherwise-closed cycle validate.
func terminalReachable(c *Config, reachable map[string]bool, branchAgents map[string]bool) bool {
	for name := range c.Agents {
		if !reachable[name] || branchAgents[name] {
			continue
		}
		for _, status := range KnownStatuses {
			if !statusCovered(c, name, status) {
				return true
			}
		}
	}
	return false
}

// fanoutBranchAgents returns the set of every agent named in any edge's
// Fanout list, across the whole config.
func fanoutBranchAgents(c *Config) map[string]bool {
	branchAgents := make(map[string]bool)
	for _, edge := range c.Edges {
		for _, m := range edge.Fanout {
			branchAgents[m] = true
		}
	}
	return branchAgents
}

// validateFanoutEdge applies the §6.3 rules that govern one fan-out edge
// (edges[i], which has already been checked to have len(Fanout) > 0):
// members must be defined agents, not "human", not duplicated, not the
// edge's own from/to agent, and at least 2 of them; the edge itself must not
// set loop or signal, target "human", fan out from the wildcard, or join back
// into its own source. fanoutOwner tracks, across the whole config, which
// edge index first claimed each branch agent — an agent may fan out from at
// most one edge (rule 11), because its worktree branch identity would
// otherwise be reused under two different fork bases.
func validateFanoutEdge(c *Config, i int, edge Edge, fanoutOwner map[string]int) []error {
	var errs []error

	if edge.Loop {
		errs = append(errs, fmt.Errorf("edge[%d]: fanout edges must not set loop", i))
	}
	// A fan-out traversal consumes no budget of any kind, and `loop` above is
	// forbidden on it, so a fan-out edge that can be re-resolved by its own
	// downstream agent is an unbounded, paid, single-edge cycle: N+1 agent
	// turns per lap, forever, with nothing in tbot able to stop it (only
	// budgets.cost_max_usd even notices, and only for harnesses that report
	// cost). Exactly two shapes make that cycle expressible in one edge, and
	// both are refused here rather than guessed at:
	//
	//   - from == "*": the wildcard tier of resolveEdge matches EVERY agent,
	//     including the join, so `join <on>` re-resolves this very edge and
	//     forks again. Note that rule 6 below ("must not contain the from
	//     agent") is vacuous for "*", and the leaf rule exempts a wildcard
	//     From, so nothing else catches this.
	//   - to == from: the join IS the source, so the source re-emitting `on`
	//     re-forks immediately.
	//
	// A longer cycle (fan-out to a join, then a chain of ordinary edges back
	// to the source) is bounded the ordinary way: the author marks the return
	// edge loop: true and it consumes budgets.critic_loop_max. That escape
	// hatch does not exist for a single-edge cycle, which is why these are
	// load-time errors instead of a runtime check.
	if edge.From == "*" {
		errs = append(errs, fmt.Errorf("edge[%d]: fanout edges must not have from: %q (a wildcard fan-out is re-matched by its own join and forks forever, and loop is forbidden on a fan-out edge)", i, "*"))
	}
	if edge.To == edge.From {
		errs = append(errs, fmt.Errorf("edge[%d]: fanout edges must not have to equal from (%q): the join would re-fork on the same status, and loop is forbidden on a fan-out edge", i, edge.From))
	}
	if edge.Signal != "" {
		errs = append(errs, fmt.Errorf("edge[%d]: fanout edges must not set signal", i))
	}
	if edge.To == "human" {
		errs = append(errs, fmt.Errorf("edge[%d]: fanout edges must not have to: \"human\"", i))
	}
	if len(edge.Fanout) < 2 {
		errs = append(errs, fmt.Errorf("edge[%d]: fanout: must have at least 2 agents, got %d", i, len(edge.Fanout)))
	}

	seenMembers := make(map[string]bool, len(edge.Fanout))
	for _, m := range edge.Fanout {
		if m == "human" {
			errs = append(errs, fmt.Errorf("edge[%d]: fanout: must not contain %q", i, "human"))
			continue
		}
		if _, ok := c.Agents[m]; !ok {
			errs = append(errs, fmt.Errorf("edge[%d]: fanout: undefined agent %q", i, m))
		}
		if seenMembers[m] {
			errs = append(errs, fmt.Errorf("edge[%d]: fanout: duplicate agent %q", i, m))
		}
		seenMembers[m] = true
		if m == edge.To {
			errs = append(errs, fmt.Errorf("edge[%d]: fanout: must not contain the join target %q", i, m))
		}
		if m == edge.From {
			errs = append(errs, fmt.Errorf("edge[%d]: fanout: must not contain the from agent %q", i, m))
		}
		if owner, ok := fanoutOwner[m]; ok && owner != i {
			errs = append(errs, fmt.Errorf("edge[%d]: fanout: agent %q also fans out from edge[%d]", i, m, owner))
		} else if !ok {
			fanoutOwner[m] = i
		}
	}

	return errs
}

// validateFanoutBranchAgents applies the leaf rule (§6.3 rule 10) to every
// agent named in any edge's Fanout: a branch agent must not be the config's
// start agent, must not be the To of any edge (a branch is never itself a
// join), and must not be the non-wildcard From of any edge (a branch's
// status is never edge-resolved). This single rule statically forbids
// nested fan-out, a loop or human/signal pause inside a branch, and a branch
// reachable by two paths, so resolveEdge in internal/workflow never needs to
// special-case a branch agent at runtime.
func validateFanoutBranchAgents(c *Config, branchAgents map[string]bool) []error {
	var errs []error

	names := make([]string, 0, len(branchAgents))
	for name := range branchAgents {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, b := range names {
		if b == c.Start {
			errs = append(errs, fmt.Errorf("fanout: branch agent %q must not be the start agent", b))
		}
		for j, e := range c.Edges {
			if e.To == b {
				errs = append(errs, fmt.Errorf("edge[%d]: fanout: branch agent %q must not be the to of an edge", j, b))
			}
			if e.From == b && e.From != "*" {
				errs = append(errs, fmt.Errorf("edge[%d]: fanout: branch agent %q must not be the from of an edge", j, b))
			}
		}
	}

	return errs
}

// statusCovered reports whether some edge (exact from=agent, or wildcard
// from="*") handles the given status.
func statusCovered(c *Config, agent, status string) bool {
	for _, edge := range c.Edges {
		if edge.On == status && (edge.From == agent || edge.From == "*") {
			return true
		}
	}
	return false
}
