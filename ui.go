package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
)

var markdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	goldmark.WithRendererOptions(html.WithHardWraps()),
)

func renderMarkdown(src string) (template.HTML, error) {
	var buf bytes.Buffer
	if err := markdown.Convert([]byte(src), &buf); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}

const sessionCookieName = "gobrain_session"

func (s *server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isHTTPS(r),
		MaxAge:   60 * 60 * 24 * 30,
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
}

func (s *server) currentSession(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	ok, err := s.store.HasSession(c.Value)
	if err != nil || !ok {
		return "", false
	}
	return c.Value, true
}

func (s *server) uiAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.currentSession(r); !ok {
			http.Redirect(w, r, "/ui/login", http.StatusFound)
			return
		}
		next(w, r)
	}
}

var uiFuncs = template.FuncMap{
	"tokens": func(n int) string { return formatThousands(n / 4) },
	"nodeCtx": func(ns string, n any) map[string]any {
		return map[string]any{"NS": ns, "Node": n}
	},
	"isArchiveFolder": func(name string) bool {
		switch name {
		case "archive", "archived", "deleted":
			return true
		}
		return false
	},
	"snippet": func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.ReplaceAll(s, "\n", " ")
		if len(s) > 140 {
			return s[:140] + "…"
		}
		return s
	},
	"dict": func(pairs ...any) map[string]any {
		m := make(map[string]any, len(pairs)/2)
		for i := 0; i+1 < len(pairs); i += 2 {
			k, _ := pairs[i].(string)
			m[k] = pairs[i+1]
		}
		return m
	},
}

func formatThousands(n int) string {
	s := strconv.Itoa(n)
	if n < 1000 {
		return s
	}
	out := make([]byte, 0, len(s)+len(s)/3)
	for i := 0; i < len(s); i++ {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	return string(out)
}

// uiTemplates holds every page and fragment under web/templates, parsed once
// at startup so a template error fails the process, not a request.
var uiTemplates = template.Must(template.New("ui").Funcs(uiFuncs).ParseFS(webFS, "web/templates/*.html"))

func renderUI(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	renderUITo(w, name, data)
}

// renderUITo renders into a response whose headers the caller has written.
// Templates render to a buffer first so a failure yields a clean 500 rather
// than half a page.
func renderUITo(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := uiTemplates.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	_, _ = buf.WriteTo(w)
}

// chromeData is the shared header context — currently just the global
// inbox count. Every authed view computes it and threads it through the template.
type chromeData struct {
	InboxCount int
}

func (s *server) chrome() chromeData {
	n, _ := s.store.GlobalPendingCount()
	return chromeData{InboxCount: n}
}

func (s *server) handleUILoginGet(w http.ResponseWriter, r *http.Request) {
	renderUI(w, "login", map[string]any{"Error": r.URL.Query().Get("error")})
}

func (s *server) handleUILoginPost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	ip := s.clientIP(r)
	if s.limiter.blocked(ip) {
		http.Redirect(w, r, "/ui/login?error=locked", http.StatusFound)
		return
	}
	if !secretsEqual(r.PostFormValue("password"), s.cfg.frontendPassword) {
		s.limiter.fail(ip)
		http.Redirect(w, r, "/ui/login?error=1", http.StatusFound)
		return
	}
	tok := randHex(32)
	if err := s.store.CreateSession(tok); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.setSessionCookie(w, r, tok)
	http.Redirect(w, r, "/ui/", http.StatusFound)
}

func (s *server) handleUILogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		if err := s.store.DeleteSession(c.Value); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	clearSessionCookie(w)
	http.Redirect(w, r, "/ui/login", http.StatusFound)
}

type treeNode struct {
	Name       string
	FullPath   string
	IsFile     bool
	File       FileEntry
	Children   []*treeNode
	Size       int // bytes, excluding archive subtrees
	Pending    int // count of pending files in subtree (or 1 if leaf has pending)
	HasPending bool
}

func buildTree(files []FileEntry) *treeNode {
	root := &treeNode{}
	for _, f := range files {
		parts := splitPath(f.Filename)
		node := root
		for i, p := range parts {
			child := findChild(node, p)
			if child == nil {
				child = &treeNode{
					Name:     p,
					FullPath: strings.Join(parts[:i+1], "/"),
				}
				node.Children = append(node.Children, child)
			}
			node = child
		}
		node.IsFile = true
		node.File = f
		node.HasPending = f.HasPending
	}
	rollupAndSort(root)
	return root
}

func splitPath(s string) []string {
	parts := strings.Split(s, "/")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{s}
	}
	return out
}

func findChild(n *treeNode, name string) *treeNode {
	for _, c := range n.Children {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// rollupAndSort computes Size + Pending bottom-up. Archive subtrees (folders
// named "archive", "archived", "deleted" at any level) are excluded from the
// Size and Pending totals of their ancestors so the headline numbers reflect
// active content only — matches Phase 11.1 tree-tool behavior.
func rollupAndSort(n *treeNode) {
	if n.IsFile {
		n.Size = n.File.Size
		if n.HasPending {
			n.Pending = 1
		}
	} else {
		n.Size = 0
		n.Pending = 0
		for _, c := range n.Children {
			rollupAndSort(c)
			if isArchiveName(c.Name) {
				continue
			}
			n.Size += c.Size
			n.Pending += c.Pending
		}
	}
	sort.Slice(n.Children, func(i, j int) bool {
		a, b := n.Children[i], n.Children[j]
		if a.IsFile != b.IsFile {
			return !a.IsFile
		}
		return a.Name < b.Name
	})
}

func isArchiveName(s string) bool {
	switch s {
	case "archive", "archived", "deleted":
		return true
	}
	return false
}

type namespaceGroup struct {
	Namespace    string
	Tree         *treeNode
	TotalSize    int
	PendingCount int
	Tags         []string
}

func (s *server) handleUIHome(w http.ResponseWriter, r *http.Request) {
	namespaces, err := s.store.ListNamespaces()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// A closed namespace stays off the home page unless asked for by name —
	// e.g. landing here after uploading into it.
	if want := uiNamespace(r.URL.Query().Get("ns")); want != "" && !slices.Contains(namespaces, want) {
		closed, err := s.store.IsNamespaceClosed(want)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if closed {
			namespaces = append(namespaces, want)
		}
	}
	groups := make([]namespaceGroup, 0, len(namespaces))
	grandTotal := 0
	for _, ns := range namespaces {
		files, err := s.store.List(ns)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		tree := buildTree(files)
		grandTotal += tree.Size
		tags, err := s.store.TagsFor(ns)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		groups = append(groups, namespaceGroup{
			Namespace:    ns,
			Tree:         tree,
			TotalSize:    tree.Size,
			PendingCount: tree.Pending,
			Tags:         tags,
		})
	}
	// Pin `global` to the bottom regardless of alphabetical order; everything
	// else stays in the order ListNamespaces returned (alphabetical).
	sort.SliceStable(groups, func(i, j int) bool {
		return groups[j].Namespace == "global" && groups[i].Namespace != "global"
	})
	renderUI(w, "home", map[string]any{
		"Groups":     groups,
		"GrandTotal": grandTotal,
		"Chrome":     s.chrome(),
	})
}

func (s *server) handleUIFile(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("name")
	content, newVal, updatedAt, err := s.store.ReadEntry(ns, name)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	hasPending := newVal.Valid
	displayed := content
	if hasPending {
		displayed = newVal.String
	}
	fromNS, fromName, hasMovedFrom, err := s.store.MovedFrom(ns, name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data := map[string]any{
		"Namespace":          ns,
		"Filename":           name,
		"Content":            content,
		"New":                "",
		"Displayed":          displayed,
		"UpdatedAt":          updatedAt,
		"Size":               len(displayed),
		"HasPending":         hasPending,
		"HasMovedFrom":       hasMovedFrom,
		"MovedFromNamespace": fromNS,
		"MovedFromFilename":  fromName,
		"IsArchived":         isArchivePath(name),
		"Chrome":             s.chrome(),
	}
	if hasPending {
		data["New"] = newVal.String
	}
	// Default thread: unreviewed only, 20 most recent.
	// `?history=1` flips the toggle on so reviewed comments render too.
	includeHistory := r.URL.Query().Get("history") == "1"
	comments, err := s.store.ListComments(ns, name, includeHistory, 20, 0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data["Comments"] = comments
	data["CommentsHaveMore"] = len(comments) == 20
	data["IncludeHistory"] = includeHistory

	if strings.HasSuffix(strings.ToLower(name), ".md") && !hasPending {
		rendered, err := renderMarkdown(displayed)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data["Rendered"] = rendered
	}
	renderUI(w, "file", data)
}

func (s *server) handleUIEditGet(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("name")
	content, _, err := s.store.Read(ns, name)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	renderUI(w, "edit", map[string]any{
		"Namespace": ns,
		"Filename":  name,
		"Content":   content,
		"Chrome":    s.chrome(),
	})
}

func (s *server) handleUIEditPost(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("name")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	content := r.FormValue("content")
	comment := strings.TrimSpace(r.FormValue("comment"))
	alreadyReviewed := r.FormValue("already_reviewed") == "1"

	if err := s.store.Write(ns, name, content); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if comment != "" {
		if err := s.store.InsertComment(ns, name, comment); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if alreadyReviewed {
		// The move (if any) already took effect; approving just blesses the
		// current state, so the file stays where it is.
		if err := s.store.Review(ns, name); err != nil && !errors.Is(err, ErrNoPending) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	http.Redirect(w, r, "/ui/file?"+url.Values{"ns": {ns}, "name": {name}}.Encode(), http.StatusFound)
}

func (s *server) handleUIArchive(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("name")
	dst := "archived/" + name
	if err := s.store.Move(ns, name, ns, dst); err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrDestinationExists) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/ui/", http.StatusFound)
}

// The namespaces management tab owns a namespace's lifecycle: its closed bit and
// its tags. All of it is UI-only — there is no MCP equivalent for closing or
// tagging. Every action here redirects back to the tab.

func (s *server) handleUINamespaces(w http.ResponseWriter, r *http.Request) {
	records, err := s.store.NamespaceRecords()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	renderUI(w, "namespaces", map[string]any{
		"Records": records,
		"Chrome":  s.chrome(),
	})
}

func (s *server) handleUINamespaceClose(w http.ResponseWriter, r *http.Request) {
	s.setNamespaceClosed(w, r, true)
}

func (s *server) handleUINamespaceReopen(w http.ResponseWriter, r *http.Request) {
	s.setNamespaceClosed(w, r, false)
}

func (s *server) setNamespaceClosed(w http.ResponseWriter, r *http.Request, closed bool) {
	ns := r.URL.Query().Get("ns")
	if err := s.store.SetNamespaceClosed(ns, closed); err != nil && !errors.Is(err, ErrNotFound) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/ui/namespaces", http.StatusFound)
}

func (s *server) handleUINamespaceTagAdd(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	ns := r.URL.Query().Get("ns")
	tag := strings.TrimSpace(r.FormValue("tag"))
	if tag != "" {
		if err := s.store.AddNamespaceTag(ns, tag); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	http.Redirect(w, r, "/ui/namespaces", http.StatusFound)
}

func (s *server) handleUINamespaceTagRemove(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	tag := r.URL.Query().Get("tag")
	if err := s.store.RemoveNamespaceTag(ns, tag); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/ui/namespaces", http.StatusFound)
}

func (s *server) handleUIDelete(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("name")
	dst := "deleted/" + name
	if err := s.store.Move(ns, name, ns, dst); err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrDestinationExists) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/ui/", http.StatusFound)
}

func (s *server) handleUIHardDelete(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("name")
	if err := s.store.Delete(ns, name); err != nil && !errors.Is(err, ErrNotFound) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/ui/", http.StatusFound)
}

func (s *server) handleUINewGet(w http.ResponseWriter, r *http.Request) {
	renderUI(w, "new", map[string]any{
		"Namespace": r.URL.Query().Get("ns"),
		"Chrome":    s.chrome(),
	})
}

func (s *server) handleUINewPost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	ns := uiNamespace(r.FormValue("namespace"))
	name := strings.TrimSpace(r.FormValue("filename"))
	content := r.FormValue("content")
	comment := strings.TrimSpace(r.FormValue("comment"))
	alreadyReviewed := r.FormValue("already_reviewed") == "1"
	if ns == "" || name == "" {
		http.Error(w, "namespace and filename are required", http.StatusBadRequest)
		return
	}
	if err := s.store.Write(ns, name, content); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if comment != "" {
		if err := s.store.InsertComment(ns, name, comment); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if alreadyReviewed {
		if err := s.store.Review(ns, name); err != nil && !errors.Is(err, ErrNoPending) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	http.Redirect(w, r, "/ui/file?"+url.Values{"ns": {ns}, "name": {name}}.Encode(), http.StatusFound)
}

func (s *server) handleUIReview(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("name")
	// The move (if any) already took effect; approving just blesses the current
	// state, so the file stays where it is.
	if err := s.store.Review(ns, name); err != nil && !errors.Is(err, ErrNoPending) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.URL.Query().Get("return") == "inbox" {
		http.Redirect(w, r, "/ui/inbox", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/ui/file?"+url.Values{"ns": {ns}, "name": {name}}.Encode(), http.StatusFound)
}

// handleUIReviewFolder approves every pending file under a namespace/folder
// prefix in one shot. An empty prefix approves the whole namespace. Matching
// mirrors the inbox tree: the prefix is a folder FullPath, so a file belongs to
// it when its path equals the prefix or sits beneath `prefix/`.
func (s *server) handleUIReviewFolder(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	prefix := r.URL.Query().Get("prefix")
	files, err := s.store.PendingFiles()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, f := range files {
		if f.Namespace != ns {
			continue
		}
		if prefix != "" && f.Filename != prefix && !strings.HasPrefix(f.Filename, prefix+"/") {
			continue
		}
		if err := s.store.Review(ns, f.Filename); err != nil && !errors.Is(err, ErrNoPending) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	http.Redirect(w, r, "/ui/inbox", http.StatusFound)
}

func (s *server) handleUIReject(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("name")
	// Rejecting an unreviewed move sends the file back to its origin — capture
	// it first so the redirect follows the file there.
	fromNS, fromName, hasMove, _ := s.store.MovedFrom(ns, name)
	if err := s.store.Reject(ns, name); err != nil && !errors.Is(err, ErrNoPending) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if hasMove {
		ns, name = fromNS, fromName
	}
	http.Redirect(w, r, "/ui/file?"+url.Values{"ns": {ns}, "name": {name}}.Encode(), http.StatusFound)
}

func (s *server) handleUIComments(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	name := r.URL.Query().Get("file")
	includeReviewed := r.URL.Query().Get("include_reviewed") == "1"
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	comments, err := s.store.ListComments(ns, name, includeReviewed, 20, offset)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	renderUI(w, "comments_fragment", map[string]any{
		"Comments":        comments,
		"NextOffset":      offset + len(comments),
		"HaveMore":        len(comments) == 20,
		"Namespace":       ns,
		"Filename":        name,
		"IncludeReviewed": includeReviewed,
	})
}

// inboxNode is the inbox counterpart of treeNode: a folder/file tree built from
// pending files. It carries the full PendingFile on leaves so the inbox view can
// render the moved-from tag, comment snippet, and Approve button per file.
type inboxNode struct {
	Name     string
	FullPath string // path within the namespace
	IsFile   bool
	File     PendingFile
	Children []*inboxNode
	Pending  int // count of pending file leaves in this subtree
}

// inboxGroup wraps one namespace's pending tree, like the home view's
// namespaceGroup. `global` is pinned to the top; the rest are alphabetical.
type inboxGroup struct {
	Namespace string
	Tree      *inboxNode
	Pending   int
}

func findInboxChild(n *inboxNode, name string) *inboxNode {
	for _, c := range n.Children {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// buildInboxGroups turns the flat pending list into one folder tree per
// namespace. Folders sort before files, then alphabetically; single-child folder
// chains are collapsed (VS Code "compact folders") so deep paths stay shallow.
func buildInboxGroups(files []PendingFile) []inboxGroup {
	roots := map[string]*inboxNode{}
	for _, f := range files {
		root := roots[f.Namespace]
		if root == nil {
			root = &inboxNode{}
			roots[f.Namespace] = root
		}
		parts := splitPath(f.Filename)
		node := root
		for i, p := range parts {
			child := findInboxChild(node, p)
			if child == nil {
				child = &inboxNode{Name: p, FullPath: strings.Join(parts[:i+1], "/")}
				node.Children = append(node.Children, child)
			}
			node = child
		}
		node.IsFile = true
		node.File = f
	}
	groups := make([]inboxGroup, 0, len(roots))
	for ns, root := range roots {
		rollupInbox(root)
		compactInbox(root)
		groups = append(groups, inboxGroup{Namespace: ns, Tree: root, Pending: root.Pending})
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].Namespace == "global" {
			return groups[j].Namespace != "global"
		}
		if groups[j].Namespace == "global" {
			return false
		}
		return groups[i].Namespace < groups[j].Namespace
	})
	return groups
}

// rollupInbox computes the pending leaf count bottom-up and sorts each level
// folders-first then alphabetically.
func rollupInbox(n *inboxNode) {
	if n.IsFile {
		n.Pending = 1
		return
	}
	n.Pending = 0
	for _, c := range n.Children {
		rollupInbox(c)
		n.Pending += c.Pending
	}
	sort.Slice(n.Children, func(i, j int) bool {
		a, b := n.Children[i], n.Children[j]
		if a.IsFile != b.IsFile {
			return !a.IsFile
		}
		return a.Name < b.Name
	})
}

// compactInbox merges any folder that has a single folder child into that child,
// joining their names with "/" (e.g. `a` → `b` → c.md becomes `a/b` → c.md). The
// namespace root is never merged into, and folders holding a file are left alone.
func compactInbox(n *inboxNode) {
	for _, c := range n.Children {
		for !c.IsFile && len(c.Children) == 1 && !c.Children[0].IsFile {
			sub := c.Children[0]
			c.Name = c.Name + "/" + sub.Name
			c.FullPath = sub.FullPath
			c.Children = sub.Children
		}
		compactInbox(c)
	}
}

func (s *server) handleUIInbox(w http.ResponseWriter, r *http.Request) {
	files, err := s.store.PendingFiles()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	renderUI(w, "inbox", map[string]any{
		"Groups": buildInboxGroups(files),
		"Total":  len(files),
		"Chrome": s.chrome(),
	})
}

// handleUIExport streams a zip of all non-archive entries in a namespace.
// Slashes in filenames are replaced with '-' so the zip is flat. Content is COALESCE(new, old).
func (s *server) handleUIExport(w http.ResponseWriter, r *http.Request) {
	// path: /ui/export/{ns}.zip
	rest := strings.TrimPrefix(r.URL.Path, "/ui/export/")
	ns := strings.TrimSuffix(rest, ".zip")
	if ns == "" || strings.Contains(ns, "/") {
		http.NotFound(w, r)
		return
	}
	files, err := s.store.List(ns)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	includeArchive := r.URL.Query().Get("include_archive") == "1"
	files = excludeDeleted(files)
	if !includeArchive {
		files = excludeArchive(files)
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+ns+`.zip"`)
	zw := zip.NewWriter(w)
	defer zw.Close()
	for _, f := range files {
		content, _, err := s.store.Read(ns, f.Filename)
		if err != nil {
			continue
		}
		fw, err := zw.Create(strings.ReplaceAll(f.Filename, "/", "-"))
		if err != nil {
			return
		}
		if _, err := fw.Write([]byte(content)); err != nil {
			return
		}
	}
}

func (s *server) registerUIRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /ui/login", s.handleUILoginGet)
	mux.HandleFunc("POST /ui/login", s.handleUILoginPost)
	mux.HandleFunc("GET /ui/logout", s.handleUILogout)
	mux.HandleFunc("GET /ui/", s.uiAuth(s.handleUIHome))
	mux.HandleFunc("GET /ui/file", s.uiAuth(s.handleUIFile))
	mux.HandleFunc("GET /ui/edit", s.uiAuth(s.handleUIEditGet))
	mux.HandleFunc("POST /ui/edit", s.uiAuth(s.handleUIEditPost))
	mux.HandleFunc("POST /ui/archive", s.uiAuth(s.handleUIArchive))
	mux.HandleFunc("GET /ui/namespaces", s.uiAuth(s.handleUINamespaces))
	mux.HandleFunc("POST /ui/ns-close", s.uiAuth(s.handleUINamespaceClose))
	mux.HandleFunc("POST /ui/ns-reopen", s.uiAuth(s.handleUINamespaceReopen))
	mux.HandleFunc("POST /ui/ns-tag-add", s.uiAuth(s.handleUINamespaceTagAdd))
	mux.HandleFunc("POST /ui/ns-tag-remove", s.uiAuth(s.handleUINamespaceTagRemove))
	mux.HandleFunc("POST /ui/delete", s.uiAuth(s.handleUIDelete))
	mux.HandleFunc("POST /ui/hard-delete", s.uiAuth(s.handleUIHardDelete))
	mux.HandleFunc("GET /ui/new", s.uiAuth(s.handleUINewGet))
	mux.HandleFunc("POST /ui/new", s.uiAuth(s.handleUINewPost))
	mux.HandleFunc("POST /ui/upload/check", s.uiAuth(s.handleUIUploadCheck))
	mux.HandleFunc("POST /ui/upload", s.uiAuth(s.handleUIUpload))
	mux.HandleFunc("POST /ui/review", s.uiAuth(s.handleUIReview))
	mux.HandleFunc("POST /ui/review-folder", s.uiAuth(s.handleUIReviewFolder))
	mux.HandleFunc("POST /ui/reject", s.uiAuth(s.handleUIReject))
	mux.HandleFunc("GET /ui/comments", s.uiAuth(s.handleUIComments))
	mux.HandleFunc("GET /ui/inbox", s.uiAuth(s.handleUIInbox))
	mux.HandleFunc("GET /ui/export/", s.uiAuth(s.handleUIExport))
}

// uiNamespace normalizes a UI namespace field (upload and manual entry).
// Namespace names are case-insensitive, so fold to lowercase as the MCP tools do.
func uiNamespace(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

type uploadCheckResponse struct {
	OK bool `json:"ok"`
	UploadPlan
}

// handleUIUploadCheck takes {namespace, files: [{path, size}]} — paths only, no
// contents — and returns the plan.
func (s *server) handleUIUploadCheck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Namespace string           `json:"namespace"`
		Files     []UploadFileSpec `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxUploadCheckBytes)).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	ns := uiNamespace(req.Namespace)
	if ns == "" {
		http.Error(w, "namespace is required", http.StatusBadRequest)
		return
	}
	plan, err := s.store.PlanUpload(ns, req.Files)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, uploadCheckResponse{OK: plan.OK(), UploadPlan: plan})
}

// handleUIUpload takes a multipart form: namespace, comment, already_reviewed,
// and parallel `path` values / `file` parts. Blocked batches get 409 with the
// plan as JSON; success redirects to the namespace's tree at the uploaded
// root folder.
func (s *server) handleUIUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(uploadFormMemoryBytes); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	ns := uiNamespace(r.FormValue("namespace"))
	comment := strings.TrimSpace(r.FormValue("comment"))
	reviewed := r.FormValue("already_reviewed") == "1"
	paths := r.MultipartForm.Value["path"]
	parts := r.MultipartForm.File["file"]
	if ns == "" || len(paths) == 0 || len(paths) != len(parts) {
		http.Error(w, "namespace and matching path/file pairs are required", http.StatusBadRequest)
		return
	}
	docs := make([]UploadFile, len(paths))
	for i, fh := range parts {
		f, err := fh.Open()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Read one byte past the cap so an oversized file is still seen as
		// oversized by the plan without buffering all of it.
		b, err := io.ReadAll(io.LimitReader(f, maxUploadFileBytes+1))
		f.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		docs[i] = UploadFile{Path: paths[i], Content: string(b)}
	}
	err := s.store.Upload(ns, docs, comment, reviewed)
	var blocked *UploadBlockedError
	if errors.As(err, &blocked) {
		writeJSON(w, http.StatusConflict, uploadCheckResponse{OK: false, UploadPlan: blocked.Plan})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, uploadLanding(ns, paths), http.StatusSeeOther)
}

// uploadLanding is the home tree with the namespace selected, opened at the
// uploaded root folder when every file shares one.
func uploadLanding(ns string, paths []string) string {
	v := url.Values{"ns": {ns}}
	roots := map[string]bool{}
	for _, p := range paths {
		root, _, found := strings.Cut(p, "/")
		if !found {
			root = ""
		}
		roots[root] = true
	}
	if len(roots) == 1 {
		for root := range roots {
			if root != "" {
				v.Set("open", root)
			}
		}
	}
	return "/ui/?" + v.Encode()
}
