package server

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/lesomnus/darak/internal/vfs"
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// The files, for tools that speak WebDAV: rclone, and the library there is for it
// in every language.
//
// It is a second way to say what /api/files says and not a second way in. Every
// request ends in the same vfs call as the route beside it, as the same person,
// and the kernel answers both. What is here is the protocol around that.
//
// Part of the protocol, on purpose. There is no LOCK, so nothing mounts it for
// writing: a drive is SMB's, which has the locks that make one safe. There is no
// COPY and no PROPPATCH, which are nothing this server does. So it claims no
// compliance class: it would be claiming what it does not have, and the tools it
// is for do not ask.

// davMethods is what there is, as `Allow` says it.
const davMethods = "OPTIONS, GET, HEAD, PROPFIND, PUT, DELETE, MKCOL, MOVE"

// davChallenge asks for Basic, because that is what these tools have a box for.
// What goes in it is still a key.
const davChallenge = `Basic realm="darak", charset="UTF-8"`

// handleDav is everything under /dav/.
func (s *Server) handleDav(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Tokens == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Allow", davMethods)

	var (
		need access
		next http.HandlerFunc
	)
	switch r.Method {
	case http.MethodOptions:
		// Says nothing of anybody's, and is asked before anybody has said who they
		// are.
		w.WriteHeader(http.StatusOK)
		return
	case http.MethodGet, http.MethodHead:
		need, next = reading, s.davGet
	case "PROPFIND":
		need, next = reading, s.davPropfind
	case http.MethodPut:
		need, next = writing, s.davPut
	case http.MethodDelete:
		need, next = writing, s.davDelete
	case "MKCOL":
		need, next = writing, s.davMkcol
	case "MOVE":
		need, next = writing, s.davMove
	default:
		writeError(w, http.StatusMethodNotAllowed, r.Method+" is not among what this does: "+davMethods)
		return
	}

	// A key and nothing else. Not the session: a browser sends that by itself, and
	// a page elsewhere could have it send one of these. Not a visitor's account: a
	// tool that was given no key is one somebody forgot to give it to. And not the
	// password of the account, which every tool would then have a copy of.
	key, ok := s.presented(r)
	if !ok {
		_, key, ok = r.BasicAuth()
	}
	if !ok {
		w.Header().Set("WWW-Authenticate", davChallenge)
		writeError(w, http.StatusUnauthorized, "a key is needed, as the password; any user name will do")
		return
	}
	s.admit(need, davChallenge, next)(w, r, key)
}

// davPath is what a request is about, as vfs names it: "" for the top. A folder's
// name ends in a slash here and nowhere else.
func davPath(r *http.Request) string {
	return strings.Trim(strings.TrimPrefix(r.URL.Path, "/dav"), "/")
}

// davTop is what is at the top: the two places there are. They are written here
// and not read from the disk, which has others beside them that are the server's
// own.
var davTop = []string{"homes", "teams"}

// davFail answers a refusal of vfs's in the protocol's numbers where those are not
// what /api/files says.
func davFail(w http.ResponseWriter, err error, was map[unix.Errno]int) {
	switch {
	case errors.Is(err, vfs.ErrShareRoot), errors.Is(err, vfs.ErrCrossDomain):
		// A place this may not go to, and no argument about what is there.
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if e, ok := errors.AsType[*vfs.Errno](err); ok {
		if status, ok := was[e.Err]; ok {
			writeError(w, status, map[int]string{
				http.StatusConflict:           "the folder it would be in is not there",
				http.StatusMethodNotAllowed:   "there is something there already",
				http.StatusPreconditionFailed: "there is something there already, and this does not replace it",
			}[status])
			return
		}
	}
	writeFSError(w, err)
}

// inside is whether p is in somebody's home or a team's folder, and not one of
// those or above them: those are accounts and teams, and go with them.
func inside(p string) bool {
	root, err := vfs.DomainRoot(p)
	return err == nil && path.Clean(p) != root
}

func isDir(st *wire.Stat) bool { return st.Mode&unix.S_IFMT == unix.S_IFDIR }

func (s *Server) davGet(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), davPath(r)
	if p != "" {
		st, err := s.cfg.FS.Stat(r.Context(), user, p)
		if err != nil {
			writeFSError(w, err)
			return
		}
		if !isDir(st) {
			s.serveFile(w, r, user, p)
			return
		}
	}
	// That it is there is an answer: there are tools that ask by HEAD before they
	// ask what is in it.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "a folder; what is in it is PROPFIND's to say\n")
}

func (s *Server) davPut(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), davPath(r)
	if p == "" || strings.HasSuffix(r.URL.Path, "/") {
		writeError(w, http.StatusMethodNotAllowed, "a folder is made by MKCOL")
		return
	}
	// Part of a file is not something this can write, and writing it as the whole
	// of one is how a file is lost.
	if r.Header.Get("Content-Range") != "" {
		writeError(w, http.StatusBadRequest, "a file is written whole")
		return
	}
	mode, err := vfs.CreateMode(p)
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if s.tooLong(w, r) {
		return
	}
	st, err := s.cfg.FS.Stat(r.Context(), user, p)
	if err == nil && isDir(st) {
		writeError(w, http.StatusMethodNotAllowed, "that is a folder")
		return
	}
	there := err == nil
	if !s.mayReplace(w, r, user, p) {
		return
	}

	mode = s.inheritOtherBits(r.Context(), user, p, mode, false)
	body := http.MaxBytesReader(w, r.Body, s.cfg.MaxUpload)
	defer body.Close()
	st, err = s.cfg.FS.Write(r.Context(), user, p, body, mode)
	if err != nil {
		davFail(w, err, map[unix.Errno]int{unix.ENOENT: http.StatusConflict, unix.ENOTDIR: http.StatusConflict})
		return
	}
	w.Header().Set("ETag", etagOf(st))
	if there {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) davMkcol(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), davPath(r)
	if r.ContentLength != 0 {
		writeError(w, http.StatusUnsupportedMediaType, "a folder is made empty")
		return
	}
	if p == "" {
		writeError(w, http.StatusMethodNotAllowed, "there is something there already")
		return
	}
	mode, err := vfs.DirMode(p)
	if err != nil {
		// Nothing is made there. But a client that makes a path from its top asks
		// for each folder of it, and goes on from one it is told is there.
		if _, at := s.cfg.FS.Stat(r.Context(), user, p); at == nil {
			writeError(w, http.StatusMethodNotAllowed, "there is something there already")
			return
		}
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	mode = s.inheritOtherBits(r.Context(), user, p, mode, true)
	if err := s.cfg.FS.Mkdir(r.Context(), user, p, mode); err != nil {
		davFail(w, err, map[unix.Errno]int{
			unix.EEXIST: http.StatusMethodNotAllowed,
			unix.ENOENT: http.StatusConflict, unix.ENOTDIR: http.StatusConflict,
		})
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) davDelete(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), davPath(r)
	if !inside(p) {
		writeError(w, http.StatusForbidden, "that is a place files are in, and not one of them")
		return
	}
	if err := s.cfg.FS.Remove(r.Context(), user, p); err != nil {
		davFail(w, err, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// davMove renames, moves, or both. What is at the other end is never replaced,
// whatever `Overwrite` says: here that would be a file gone with nothing in the
// trash.
func (s *Server) davMove(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), davPath(r)
	to, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || to.Path == "" {
		writeError(w, http.StatusBadRequest, "Destination: where to")
		return
	}
	if to.Host != "" && !strings.EqualFold(to.Host, r.Host) {
		writeError(w, http.StatusBadGateway, "Destination: that is another server")
		return
	}
	rest, ok := strings.CutPrefix(to.Path, "/dav/")
	dst := strings.Trim(rest, "/")
	if !ok || !inside(dst) || !validRenameName(path.Base(dst)) {
		writeError(w, http.StatusForbidden, "Destination: not a place here a file can be")
		return
	}
	if !inside(p) {
		writeError(w, http.StatusForbidden, "that is a place files are in, and not one of them")
		return
	}
	// The one refusal has two meanings, and only the first is about this path.
	if _, err := s.cfg.FS.Stat(r.Context(), user, p); err != nil {
		writeFSError(w, err)
		return
	}
	// Cleaned to be compared, and sent as they came; see handleMove.
	if from, at := path.Clean(p), path.Clean(dst); at == from || strings.HasPrefix(at, from+"/") {
		writeError(w, http.StatusForbidden, "Destination: that is itself, or inside it")
		return
	}
	if err := s.cfg.FS.Move(r.Context(), user, p, dst); err != nil {
		davFail(w, err, map[unix.Errno]int{
			unix.EEXIST: http.StatusPreconditionFailed,
			unix.ENOENT: http.StatusConflict, unix.ENOTDIR: http.StatusConflict,
		})
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// --- PROPFIND ---

// davNode is one thing a PROPFIND answers about.
type davNode struct {
	path string
	dir  bool
	stat *wire.Stat // nil for one whose state could not be read
}

func (s *Server) davPropfind(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), davPath(r)

	depth := r.Header.Get("Depth")
	if depth != "0" && depth != "1" {
		// Everything under here, in one answer, is a walk of the tree that the
		// client has no way to bound. Absent means that too.
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, xml.Header+`<D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>`)
		return
	}
	ask, err := readPropfind(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "the body is not a propfind: "+err.Error())
		return
	}

	nodes := []davNode{{path: p, dir: true}}
	if p != "" {
		st, err := s.cfg.FS.Stat(r.Context(), user, p)
		if err != nil {
			writeFSError(w, err)
			return
		}
		nodes[0].dir, nodes[0].stat = isDir(st), st
	}
	if depth == "1" && nodes[0].dir {
		below, err := s.davList(r, user, p)
		if err != nil {
			writeFSError(w, err)
			return
		}
		nodes = append(nodes, below...)
	}

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	out := bufio.NewWriter(w)
	_, _ = out.WriteString(xml.Header + `<D:multistatus xmlns:D="DAV:">`)
	for _, n := range nodes {
		writeNode(out, n, ask)
	}
	_, _ = out.WriteString(`</D:multistatus>`)
	_ = out.Flush()
}

// davList is what is in a folder, which is what /api/files lists in it.
func (s *Server) davList(r *http.Request, user, p string) ([]davNode, error) {
	var out []davNode
	if p == "" {
		for _, name := range davTop {
			if st, err := s.cfg.FS.Stat(r.Context(), user, name); err == nil {
				out = append(out, davNode{path: name, dir: true, stat: st})
			}
		}
		return out, nil
	}
	ents, err := s.cfg.FS.ReadDir(r.Context(), user, p, true)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		// An upload in progress, which is nobody's file yet.
		if vfs.IsTempName(e.Name) {
			continue
		}
		n := davNode{path: path.Join(p, e.Name), dir: e.Type == unix.DT_DIR, stat: e.Stat}
		if e.Stat != nil {
			n.dir = isDir(e.Stat)
		}
		out = append(out, n)
	}
	return out, nil
}

// propAsk is what a PROPFIND asks for: some properties, or every one there is, or
// only what they are called.
type propAsk struct {
	names    []xml.Name
	every    bool // all there are, so one a node has not is not missed
	nameOnly bool
}

// davProps is every property there is, in the order they are answered.
var davProps = []string{"displayname", "resourcetype", "getcontentlength", "getcontenttype", "getetag", "getlastmodified"}

func readPropfind(w http.ResponseWriter, r *http.Request) (propAsk, error) {
	every := propAsk{every: true}
	for _, v := range davProps {
		every.names = append(every.names, xml.Name{Space: "DAV:", Local: v})
	}
	var in struct {
		XMLName xml.Name  `xml:"DAV: propfind"`
		All     *struct{} `xml:"DAV: allprop"`
		Names   *struct{} `xml:"DAV: propname"`
		Prop    *struct {
			Any []struct {
				XMLName xml.Name
			} `xml:",any"`
		} `xml:"DAV: prop"`
	}
	raw, err := smallBody(w, r, 64<<10)
	if err != nil {
		return propAsk{}, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return every, nil // no body asks for all of them
	}
	switch err := xml.Unmarshal(raw, &in); {
	case err != nil:
		return propAsk{}, err
	case in.Names != nil:
		every.nameOnly = true
		return every, nil
	case in.Prop == nil:
		return every, nil
	}
	ask := propAsk{}
	for _, v := range in.Prop.Any {
		ask.names = append(ask.names, v.XMLName)
	}
	return ask, nil
}

// davValue is a property of a node, as it stands in an answer, and whether the
// node has it.
func davValue(n davNode, name xml.Name) (string, bool) {
	if name.Space != "DAV:" {
		return "", false
	}
	switch name.Local {
	case "displayname":
		base := path.Base(n.path)
		if n.path == "" {
			base = "darak"
		}
		return escapeXML(base), true
	case "resourcetype":
		if n.dir {
			return "<D:collection/>", true
		}
		return "", true
	}
	if n.stat == nil {
		return "", false
	}
	switch name.Local {
	case "getlastmodified":
		return time.Unix(n.stat.MtimeSec, 0).UTC().Format(http.TimeFormat), true
	case "getcontentlength":
		return strconv.FormatInt(n.stat.Size, 10), !n.dir
	case "getetag":
		return escapeXML(etagOf(n.stat)), !n.dir
	case "getcontenttype":
		// By its name, as the file itself is answered. What is inside is not looked
		// at to list a folder.
		t := mime.TypeByExtension(path.Ext(n.path))
		if t == "" {
			t = "application/octet-stream"
		}
		return escapeXML(t), !n.dir
	}
	return "", false
}

func escapeXML(v string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(v))
	return b.String()
}

// davHref is where a node is, as a client asks for it.
func davHref(n davNode) string {
	parts := strings.Split(n.path, "/")
	for i, v := range parts {
		parts[i] = url.PathEscape(v)
	}
	at := "/dav/" + strings.Join(parts, "/")
	if n.dir && n.path != "" {
		at += "/"
	}
	return at
}

func writeNode(out *bufio.Writer, n davNode, ask propAsk) {
	var has, hasNot strings.Builder
	for _, name := range ask.names {
		value, ok := davValue(n, name)
		if !ok {
			if ask.every {
				continue
			}
			if name.Space == "DAV:" {
				fmt.Fprintf(&hasNot, "<D:%s/>", escapeXML(name.Local))
			} else {
				fmt.Fprintf(&hasNot, `<x:%s xmlns:x="%s"/>`, escapeXML(name.Local), escapeXML(name.Space))
			}
			continue
		}
		if ask.nameOnly {
			value = ""
		}
		fmt.Fprintf(&has, "<D:%s>%s</D:%s>", name.Local, value, name.Local)
	}

	_, _ = out.WriteString("<D:response><D:href>" + escapeXML(davHref(n)) + "</D:href>")
	if has.Len() > 0 || hasNot.Len() == 0 {
		_, _ = out.WriteString("<D:propstat><D:prop>" + has.String() + "</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>")
	}
	if hasNot.Len() > 0 {
		_, _ = out.WriteString("<D:propstat><D:prop>" + hasNot.String() + "</D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>")
	}
	_, _ = out.WriteString("</D:response>")
}
