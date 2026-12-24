package gh

import (
	"slices"
	"strings"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
	"github.com/k1LoW/gh-triage/profile"
	"github.com/samber/lo"
)

// wholeEnv is the name expr gives to the whole environment. In a fieldSet it
// stands for every field.
const wholeEnv = "$env"

// fieldSet holds the names the conditions of a profile refer to. GitHub spends
// most of a query on a few fields, such as mergeable, so only the used ones are
// fetched.
type fieldSet map[string]bool

// Visit implements ast.Visitor.
func (s fieldSet) Visit(node *ast.Node) {
	if id, ok := (*node).(*ast.IdentifierNode); ok {
		s[id.Value] = true
	}
}

func (s fieldSet) has(name string) bool {
	return s[wholeEnv] || s[name]
}

// usedFields returns the fields used by the actions that can run, or every
// field when a condition cannot be parsed.
func usedFields(cfg *profile.Profile) fieldSet {
	fields := fieldSet{}
	for _, a := range []profile.Action{cfg.Open, cfg.Done, cfg.Unsubscribe, cfg.Read, cfg.List} {
		if a.Max <= 0 {
			continue
		}
		for _, cond := range a.Conditions {
			if cond == "*" {
				continue
			}
			tree, err := parser.Parse(cond)
			if err != nil {
				return fieldSet{wholeEnv: true}
			}
			ast.Walk(&tree.Node, fields)
		}
	}
	if cfg.List.Max > 0 && len(cfg.List.Conditions) > 0 {
		for _, name := range printedFields {
			fields[name] = true
		}
	}
	return fields
}

// selection is a part of a GraphQL query and the condition fields it fills in.
type selection struct {
	query  string
	fields []string
	always bool // fetched even when no condition uses it, since it is cheap
}

func (s fieldSet) selectFields(selections []selection) string {
	return strings.Join(lo.FilterMap(selections, func(sel selection, _ int) (string, bool) {
		return sel.query, sel.always || slices.ContainsFunc(sel.fields, s.has)
	}), " ")
}

const actorFields = `__typename login`

// commonSelections are the fields of pull requests, issues and discussions.
var commonSelections = []selection{
	{query: `url closed author{` + actorFields + `}`, fields: []string{"html_url", "state", "open", "closed", "author", "author_is_me"}, always: true},
	{query: `labels(first:50){nodes{name}}`, fields: []string{"labels"}},
}

var assigneesSelection = selection{query: `assignees(first:20){nodes{login}}`, fields: []string{"assignees"}}

var issueSelections = slices.Concat(commonSelections, []selection{
	assigneesSelection,
	timelineSelection(false),
})

var pullRequestSelections = slices.Concat(commonSelections, []selection{
	assigneesSelection,
	{query: `isDraft merged`, fields: []string{"draft", "merged"}, always: true},
	{query: `mergeable`, fields: []string{"mergeable"}},
	{query: `mergeStateStatus`, fields: []string{"mergeable_state"}},
	{query: `reviewDecision`, fields: []string{"review_decision"}},
	// A team has no login, so its name is read into the same field.
	{query: `reviewRequests(first:30){nodes{requestedReviewer{__typename ... on User{login} ... on Bot{login} ... on Mannequin{login} ... on Team{login:name}}}}`, fields: []string{"reviewers", "review_teams"}},
	{query: `reviews(first:50){nodes{state}}`, fields: []string{"approved", "review_states"}},
	{query: `latestOpinionatedReviews(first:50){nodes{state author{` + actorFields + `}}} viewerLatestReview{state}`, fields: []string{"my_review"}},
	{query: `commits(last:1){nodes{commit{statusCheckRollup{state}}}}`, fields: []string{"passed", "failed", "in_progress", "status_passed", "checks_passed"}},
	timelineSelection(true),
})

var discussionSelections = slices.Concat(commonSelections, []selection{
	{query: `isAnswered`, fields: []string{"answered"}, always: true},
})
