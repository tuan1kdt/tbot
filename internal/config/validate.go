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

		if !terminalReachable(c, reachable) {
			errs = append(errs, fmt.Errorf("no terminal state reachable: every reachable agent covers all statuses %s", strings.Join(KnownStatuses, ", ")))
		}
	}

	return errors.Join(errs...)
}

// reachableAgents performs a BFS from c.Start over c.Edges. An edge whose To
// is "human" re-runs its From agent and reaches no new agent. A wildcard
// edge (From == "*") applies to every agent, so its To is reachable as soon
// as any agent is reachable.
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
			if edge.To == "human" {
				continue
			}
			if !visited[edge.To] {
				visited[edge.To] = true
				queue = append(queue, edge.To)
			}
		}
	}
	return visited
}

// terminalReachable reports whether at least one reachable agent leaves at
// least one of KnownStatuses uncovered by an edge (exact or wildcard). If
// every reachable agent covers all five statuses, no status can ever
// terminate the run and terminalReachable returns false.
func terminalReachable(c *Config, reachable map[string]bool) bool {
	for name := range c.Agents {
		if !reachable[name] {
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
