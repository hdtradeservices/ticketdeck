package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const endpoint = "https://api.linear.app/graphql"

// Client is a minimal read-only Linear GraphQL client. It performs no writes
// (BR-2b) and never routes data through a model (BR-2).
type Client struct {
	apiKey string
	http   *http.Client
}

func NewClient(apiKey string) *Client {
	return &Client{
		apiKey: apiKey,
		http:   &http.Client{Timeout: 20 * time.Second},
	}
}

// assignedOpenQuery fetches the current viewer's assigned issues, excluding
// completed/canceled workflow states server-side (BR-2a). Paginated.
// $since is now − DoneVisibleFor: recently-completed issues (Done in that window)
// are fetched back in so the deck can show them struck-through. Page size is 50
// (not 100) to stay under Linear's query-complexity cap now that each node also
// pulls its blocking relations.
const assignedOpenQuery = `
query AssignedOpen($after: String, $since: DateTimeOrDuration) {
  viewer {
    assignedIssues(
      first: 50
      after: $after
      orderBy: updatedAt
      filter: {
        or: [
          { state: { type: { nin: ["completed", "canceled", "duplicate"] } } }
          { state: { name: { eq: "Validate" } } }
          { and: [ { state: { type: { eq: "completed" } } } { completedAt: { gt: $since } } ] }
        ]
      }
    ) {
      nodes {
        id
        identifier
        title
        description
        priority
        priorityLabel
        branchName
        url
        completedAt
        state { name type }
        team { id key name }
        updatedAt
        attachments { nodes { url title subtitle metadata } }
        labels { nodes { name } }
        inverseRelations { nodes { type issue { identifier state { name type } } } }
        project { id name slugId url status { name type } }
      }
      pageInfo { hasNextPage endCursor }
    }
  }
}`

// issueNode is the shared GraphQL node shape for the issue fields TicketDeck
// reads — used by both the assigned-issues list and the single-issue lookup.
type issueNode struct {
	ID            string `json:"id"`
	Identifier    string `json:"identifier"`
	Title         string `json:"title"`
	Description   string `json:"description"`
	Priority      int    `json:"priority"`
	PriorityLabel string `json:"priorityLabel"`
	BranchName    string `json:"branchName"`
	URL           string `json:"url"`
	CompletedAt   string `json:"completedAt"`
	State         struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"state"`
	Team struct {
		ID   string `json:"id"`
		Key  string `json:"key"`
		Name string `json:"name"`
	} `json:"team"`
	UpdatedAt   string `json:"updatedAt"`
	Attachments struct {
		Nodes []struct {
			URL      string `json:"url"`
			Title    string `json:"title"`
			Subtitle string `json:"subtitle"`
			// Where GitHub puts the PR's state, repo, and number (subtitle is null).
			Metadata struct {
				Status   string `json:"status"` // "open" | "merged" | "closed"
				Draft    bool   `json:"draft"`
				Number   int    `json:"number"`
				RepoName string `json:"repoName"`
			} `json:"metadata"`
		} `json:"nodes"`
	} `json:"attachments"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	InverseRelations struct {
		Nodes []struct {
			Type  string `json:"type"`
			Issue struct {
				Identifier string `json:"identifier"`
				State      struct {
					Name string `json:"name"`
					Type string `json:"type"`
				} `json:"state"`
			} `json:"issue"`
		} `json:"nodes"`
	} `json:"inverseRelations"`
	Project *struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		SlugID string `json:"slugId"`
		URL    string `json:"url"`
		Status struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"status"`
	} `json:"project"`
}

// toIssue maps a GraphQL node to the Issue TicketDeck renders.
func (n issueNode) toIssue() Issue {
	issue := Issue{
		ID:          n.ID,
		TeamID:      n.Team.ID,
		Identifier:  n.Identifier,
		Title:       n.Title,
		Description: n.Description,
		Priority:    n.Priority,
		PrioLabel:   n.PriorityLabel,
		Branch:      n.BranchName,
		URL:         n.URL,
		StateName:   n.State.Name,
		StateType:   n.State.Type,
		TeamKey:     n.Team.Key,
		TeamName:    n.Team.Name,
		UpdatedAt:   n.UpdatedAt,
		CompletedAt: parseTS(n.CompletedAt),
	}
	for _, a := range n.Attachments.Nodes {
		if !isPRURL(a.URL) {
			continue
		}
		// Prefer the structured metadata; fall back to the subtitle for sources
		// that populate it instead (non-GitHub).
		state := prStateFromMeta(a.Metadata.Status, a.Metadata.Draft)
		if state == "" {
			state = prState(a.Subtitle)
		}
		issue.PRs = append(issue.PRs, PR{
			URL:    a.URL,
			Title:  a.Title,
			State:  state,
			Repo:   a.Metadata.RepoName,
			Number: a.Metadata.Number,
		})
	}
	for _, l := range n.Labels.Nodes {
		issue.Labels = append(issue.Labels, l.Name)
	}
	if p := n.Project; p != nil {
		issue.ProjectID, issue.ProjectName, issue.ProjectSlugID = p.ID, p.Name, p.SlugID
		issue.ProjectURL, issue.ProjectStatus, issue.ProjectStatusType = p.URL, p.Status.Name, p.Status.Type
	}
	// inverseRelations of type "blocks": the other issue blocks this one, i.e.
	// this issue is blocked by it.
	for _, r := range n.InverseRelations.Nodes {
		if r.Type == "blocks" {
			issue.BlockedBy = append(issue.BlockedBy, Relation{
				Identifier: r.Issue.Identifier,
				StateName:  r.Issue.State.Name,
				StateType:  r.Issue.State.Type,
			})
		}
	}
	return issue
}

// parseTS parses a Linear RFC3339 timestamp (with fractional seconds), returning
// the zero time on empty/parse error.
func parseTS(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

type gqlResponse struct {
	Data struct {
		Viewer struct {
			AssignedIssues struct {
				Nodes    []issueNode `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"assignedIssues"`
		} `json:"viewer"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// FetchAssignedOpen returns all assigned, non-completed/canceled issues for the
// authenticated user, following pagination.
func (c *Client) FetchAssignedOpen(ctx context.Context) ([]Issue, error) {
	var out []Issue
	var after string
	since := time.Now().Add(-DoneVisibleFor).UTC().Format(time.RFC3339)
	for {
		resp, err := c.query(ctx, assignedOpenQuery, map[string]any{"after": nullable(after), "since": since})
		if err != nil {
			return nil, err
		}
		ai := resp.Data.Viewer.AssignedIssues
		for _, n := range ai.Nodes {
			issue := n.toIssue()
			// Client-side guard in case the server filter is ever loosened.
			if IsHidden(issue) {
				continue
			}
			out = append(out, issue)
		}
		if !ai.PageInfo.HasNextPage {
			break
		}
		after = ai.PageInfo.EndCursor
	}
	return out, nil
}

// myProjectsQuery fetches the projects I lead. Linear has no "assigned
// project", and lead is the field that means it: membership is broad enough to
// include everything you were ever added to, which is a reading list rather
// than a work queue. Read-only (BR-2b). Paginated.
//
// Completed/canceled projects are not filtered server-side: a project that
// finished within DoneVisibleFor lingers on the deck like a done ticket, and
// ProjectHidden makes that call once, client-side, where it can also see
// whether the project still holds open tickets of mine.
const myProjectsQuery = `
query MyProjects($after: String) {
  projects(
    first: 50
    after: $after
    orderBy: updatedAt
    filter: { lead: { isMe: { eq: true } } }
  ) {
    nodes {
      id
      name
      slugId
      url
      description
      content
      priority
      priorityLabel
      progress
      scope
      health
      startDate
      targetDate
      completedAt
      updatedAt
      status { name type }
      lead { id displayName name }
      teams { nodes { key } }
    }
    pageInfo { hasNextPage endCursor }
  }
}`

type projectNode struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	SlugID        string  `json:"slugId"`
	URL           string  `json:"url"`
	Description   string  `json:"description"`
	Content       string  `json:"content"`
	Priority      int     `json:"priority"`
	PriorityLabel string  `json:"priorityLabel"`
	Progress      float64 `json:"progress"`
	Scope         float64 `json:"scope"`
	Health        string  `json:"health"`
	StartDate     string  `json:"startDate"`
	TargetDate    string  `json:"targetDate"`
	CompletedAt   string  `json:"completedAt"`
	UpdatedAt     string  `json:"updatedAt"`
	Status        struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"status"`
	Lead *struct {
		ID          string `json:"id"`
		DisplayName string `json:"displayName"`
		Name        string `json:"name"`
	} `json:"lead"`
	Teams struct {
		Nodes []struct {
			Key string `json:"key"`
		} `json:"nodes"`
	} `json:"teams"`
}

func (n projectNode) toProject() Project {
	p := Project{
		ID:          n.ID,
		Name:        n.Name,
		SlugID:      n.SlugID,
		URL:         n.URL,
		Summary:     n.Description,
		Content:     n.Content,
		Priority:    n.Priority,
		PrioLabel:   n.PriorityLabel,
		Progress:    n.Progress,
		Scope:       n.Scope,
		Health:      n.Health,
		StartDate:   n.StartDate,
		TargetDate:  n.TargetDate,
		CompletedAt: parseTS(n.CompletedAt),
		UpdatedAt:   n.UpdatedAt,
		StatusName:  n.Status.Name,
		StatusType:  n.Status.Type,
		Mine:        true,
	}
	if n.Lead != nil {
		p.LeadID = n.Lead.ID
		p.LeadName = firstNonEmpty(n.Lead.DisplayName, n.Lead.Name)
	}
	for _, t := range n.Teams.Nodes {
		p.TeamKeys = append(p.TeamKeys, t.Key)
	}
	return p
}

// FetchMyProjects returns every project I lead, following pagination.
func (c *Client) FetchMyProjects(ctx context.Context) ([]Project, error) {
	var out []Project
	var after string
	for {
		raw, err := c.postGraphQL(ctx, myProjectsQuery, map[string]any{"after": nullable(after)})
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Data struct {
				Projects struct {
					Nodes    []projectNode `json:"nodes"`
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
				} `json:"projects"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("linear: decode projects: %w", err)
		}
		if len(parsed.Errors) > 0 {
			return nil, fmt.Errorf("linear: %s", parsed.Errors[0].Message)
		}
		for _, n := range parsed.Data.Projects.Nodes {
			out = append(out, n.toProject())
		}
		if !parsed.Data.Projects.PageInfo.HasNextPage {
			break
		}
		after = parsed.Data.Projects.PageInfo.EndCursor
	}
	return out, nil
}

// firstNonEmpty returns the first non-empty string, or "".
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// issueByKeyQuery fetches a single issue by its human key (team key + number),
// so `ticketdeck describe` can show any ticket — including Done ones that the
// assigned-open list wouldn't return. Read-only (BR-2b).
const issueByKeyQuery = `
query IssueByKey($team: String!, $number: Float!) {
  issues(first: 1, filter: { team: { key: { eq: $team } }, number: { eq: $number } }) {
    nodes {
      id
      identifier
      title
      description
      priority
      priorityLabel
      branchName
      url
      state { name type }
      team { id key name }
      updatedAt
      attachments { nodes { url title subtitle metadata } }
      labels { nodes { name } }
    }
  }
}`

// FetchIssue returns a single issue by its key (e.g. "ZEN-3309").
func (c *Client) FetchIssue(ctx context.Context, key string) (Issue, error) {
	team, number, err := splitKey(key)
	if err != nil {
		return Issue{}, err
	}
	raw, err := c.postGraphQL(ctx, issueByKeyQuery, map[string]any{"team": team, "number": number})
	if err != nil {
		return Issue{}, err
	}
	var parsed struct {
		Data struct {
			Issues struct {
				Nodes []issueNode `json:"nodes"`
			} `json:"issues"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Issue{}, fmt.Errorf("linear: decode: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return Issue{}, fmt.Errorf("linear: %s", parsed.Errors[0].Message)
	}
	if len(parsed.Data.Issues.Nodes) == 0 {
		return Issue{}, fmt.Errorf("linear: no issue %s", strings.ToUpper(key))
	}
	return parsed.Data.Issues.Nodes[0].toIssue(), nil
}

const projectStatusQuery = `
query ProjectStatus($slug: String!) {
  projects(first: 1, filter: { slugId: { eq: $slug } }) {
    nodes { status { type } }
  }
}`

// FetchProjectFinished reports whether the project with this slug id is
// completed or canceled. Read-only (BR-2b).
func (c *Client) FetchProjectFinished(ctx context.Context, slugID string) (bool, error) {
	raw, err := c.postGraphQL(ctx, projectStatusQuery, map[string]any{"slug": slugID})
	if err != nil {
		return false, err
	}
	var parsed struct {
		Data struct {
			Projects struct {
				Nodes []projectNode `json:"nodes"`
			} `json:"projects"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false, fmt.Errorf("linear: decode: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return false, fmt.Errorf("linear: %s", parsed.Errors[0].Message)
	}
	if len(parsed.Data.Projects.Nodes) == 0 {
		return false, fmt.Errorf("linear: no project %s", slugID)
	}
	return Project{StatusType: parsed.Data.Projects.Nodes[0].Status.Type}.Finished(), nil
}

// splitKey parses a ticket key ("ZEN-3309") into its team key and number.
func splitKey(key string) (string, int, error) {
	key = strings.TrimSpace(strings.ToUpper(key))
	i := strings.LastIndex(key, "-")
	if i <= 0 || i == len(key)-1 {
		return "", 0, fmt.Errorf("bad ticket key %q (want e.g. ZEN-3309)", key)
	}
	n, err := strconv.Atoi(key[i+1:])
	if err != nil {
		return "", 0, fmt.Errorf("bad ticket key %q (want e.g. ZEN-3309)", key)
	}
	return key[:i], n, nil
}

func (c *Client) query(ctx context.Context, query string, vars map[string]any) (*gqlResponse, error) {
	raw, err := c.postGraphQL(ctx, query, vars)
	if err != nil {
		return nil, err
	}
	var parsed gqlResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("linear: decode: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return nil, fmt.Errorf("linear: %s", parsed.Errors[0].Message)
	}
	return &parsed, nil
}

// postGraphQL performs a GraphQL POST and returns the raw response body after
// HTTP-level checks (rate limit, non-200). Callers unmarshal into their own
// shape and check the GraphQL `errors` array.
func (c *Client) postGraphQL(ctx context.Context, query string, vars map[string]any) ([]byte, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Personal API keys go in Authorization raw; OAuth tokens use Bearer.
	if strings.HasPrefix(c.apiKey, "lin_oauth") {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	} else {
		req.Header.Set("Authorization", c.apiKey)
	}

	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)

	if res.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{RetryAfter: res.Header.Get("Retry-After")}
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("linear: http %d: %s", res.StatusCode, truncate(string(raw), 200))
	}
	return raw, nil
}

// RateLimitError signals an HTTP 429 so the caller can back off (BR-2c).
type RateLimitError struct{ RetryAfter string }

func (e *RateLimitError) Error() string {
	if e.RetryAfter != "" {
		return "linear: rate limited (retry after " + e.RetryAfter + ")"
	}
	return "linear: rate limited"
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
