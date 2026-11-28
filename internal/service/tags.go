package service

import (
	"context"
	"sort"
	"strings"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// TagCount is one tag across the repositories the caller can see.
type TagCount struct {
	Tag string `json:"tag"`
	// Repositories carrying the tag that the caller can see.
	Repositories int `json:"repositories"`
	// Manageable: of those, the ones the caller may rename it on.
	Manageable int `json:"manageable"`
}

// canManageRepo reports whether the caller may change r's settings.
func canManageRepo(ctx context.Context, r control.Repository) bool {
	return identity.IsAdmin(ctx) || r.IsManager(identity.UserID(ctx))
}

// Tags lists the tags on repositories the caller can see, with counts. Tags
// differing only in case are one tag, shown in its most common spelling.
func (s *Service) Tags(ctx context.Context) ([]TagCount, error) {
	type entry struct {
		TagCount
		spellings map[string]int
	}
	byKey := map[string]*entry{}
	err := s.eachRepository(ctx, func(r control.Repository) error {
		if r.Deleted || !visible(ctx, r) {
			return nil
		}
		manage := canManageRepo(ctx, r)
		for _, tag := range r.Tags {
			key := strings.ToLower(tag)
			e := byKey[key]
			if e == nil {
				e = &entry{spellings: map[string]int{}}
				byKey[key] = e
			}
			e.spellings[tag]++
			e.Repositories++
			if manage {
				e.Manageable++
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]TagCount, 0, len(byKey))
	for _, e := range byKey {
		best := ""
		for spelling, n := range e.spellings {
			if best == "" || n > e.spellings[best] || (n == e.spellings[best] && spelling < best) {
				best = spelling
			}
		}
		e.Tag = best
		out = append(out, e.TagCount)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Repositories != out[j].Repositories {
			return out[i].Repositories > out[j].Repositories
		}
		return strings.ToLower(out[i].Tag) < strings.ToLower(out[j].Tag)
	})
	return out, nil
}

// TagRename is the result of renaming a tag.
type TagRename struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Renamed []string `json:"renamed"`
	// TokensUpdated is filled by the HTTP layer after updating token scopes.
	TokensUpdated int `json:"tokens_updated"`
}

// RenameTag renames a tag on every repository that carries it. Tags are unique
// across the site: the new name may not exist yet (a change of case only is
// the same tag), so tags are never merged, and a rename never splits one. So
// the caller must be able to manage every repository with the tag: a site
// administrator, or a manager of all of them. A failure part way through
// renames the finished repositories back.
func (s *Service) RenameTag(ctx context.Context, from, to string) (TagRename, error) {
	from = strings.TrimSpace(from)
	norm, err := control.NormalizeTags([]string{to})
	if err != nil {
		return TagRename{}, err
	}
	if from == "" || len(norm) != 1 {
		return TagRename{}, contract.Fail("INVALID_TAG", "Name the tag to rename and its new name.", 400)
	}
	to = norm[0]
	if identity.UserID(ctx) == "" && !identity.IsAdmin(ctx) {
		return TagRename{}, contract.Fail("AUTHENTICATION_REQUIRED", "Sign in to rename tags.", 401)
	}
	out := TagRename{From: from, To: to, Renamed: []string{}}
	var targets []string
	seen, others, taken := false, 0, false
	err = s.eachRepository(ctx, func(r control.Repository) error {
		if r.Deleted {
			return nil
		}
		if !strings.EqualFold(from, to) && hasTag(r.Tags, to) {
			taken = true
		}
		if !hasTag(r.Tags, from) {
			return nil
		}
		if visible(ctx, r) {
			seen = true
		}
		if visible(ctx, r) && canManageRepo(ctx, r) {
			targets = append(targets, r.Name)
		} else {
			others++
		}
		return nil
	})
	if err != nil {
		return TagRename{}, err
	}
	switch {
	case !seen:
		return out, contract.Fail("TAG_NOT_FOUND", "No repository you can see carries this tag.", 404)
	case others > 0:
		return out, contract.Fail("TAG_MANAGEMENT_DENIED", "Tag "+from+" is also on repositories you do not manage; a rename covers every repository with the tag, so ask a site administrator.", 403)
	case taken:
		return out, contract.Fail("TAG_EXISTS", "Tag "+to+" already exists; tags are unique across the site and are not merged, so choose another name.", 409)
	}
	respell := func(name, old, next string) error {
		_, err := control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
			tags := make([]string, 0, len(r.Tags))
			for _, t := range r.Tags {
				if strings.EqualFold(t, old) {
					t = next
				}
				tags = append(tags, t)
			}
			normalized, err := control.NormalizeTags(tags)
			if err != nil {
				return err
			}
			r.Tags = normalized
			return nil
		})
		return err
	}
	for _, name := range targets {
		if err := respell(name, from, to); err != nil {
			for _, done := range out.Renamed {
				_ = respell(done, to, from)
			}
			return TagRename{From: from, To: to, Renamed: []string{}}, err
		}
		out.Renamed = append(out.Renamed, name)
	}
	return out, nil
}

func hasTag(tags []string, tag string) bool {
	for _, t := range tags {
		if strings.EqualFold(t, tag) {
			return true
		}
	}
	return false
}

// canonicalTags spells each tag the way other repositories already do, so a
// tag differing only in case is the same tag rather than a second one. A
// registry that cannot be read leaves the tags as given.
func (s *Service) canonicalTags(ctx context.Context, tags []string, except string) []string {
	if len(tags) == 0 {
		return tags
	}
	want := map[string]bool{}
	for _, t := range tags {
		want[strings.ToLower(t)] = true
	}
	spelling := map[string]string{}
	_ = s.eachRepository(ctx, func(r control.Repository) error {
		if r.Deleted || r.Name == except {
			return nil
		}
		for _, t := range r.Tags {
			key := strings.ToLower(t)
			if want[key] && spelling[key] == "" {
				spelling[key] = t
			}
		}
		return nil
	})
	out := make([]string, len(tags))
	for i, t := range tags {
		if existing := spelling[strings.ToLower(t)]; existing != "" {
			t = existing
		}
		out[i] = t
	}
	return out
}
