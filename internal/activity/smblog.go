package activity

import (
	"strings"
	"time"
)

// Reading smbd's full_audit output.
//
// The module is configured (see deploy/*/entrypoint.sh) with
//
//	full_audit:prefix = %u|%I|%S
//
// so a line is  user|clientIP|share|op|result|...  with the remaining fields
// depending on the operation. Samba writes it into its own log, where the
// payload sits on the line AFTER a header:
//
//	[2026/08/08 12:21:13.698792,  1] .../vfs_full_audit.c:637(do_log)
//	  alice|127.0.0.1|team-a|unlinkat|ok|/srv/data/teams/team-a/final.txt
//
// Three things about that output are not obvious and all three were found by
// running it rather than by reading about it:
//
//  1. An INVALID OPERATION NAME DOES NOT DISABLE AUDITING, IT BREAKS THE SHARE.
//     `full_audit:success = mkdir` makes smb_full_audit_connect fail the
//     connect outright. The names in Samba 4.22 are the *at() forms —
//     mkdirat, unlinkat, renameat — not mkdir/unlink/rename. Hence
//     ValidateOpNames, run at startup against the binary that will serve.
//
//  2. Samba CREATES A DIRECTORY UNDER A TEMPORARY NAME and renames it:
//     mkdirat on `.::TMPNAME:D:4707%1755…:sub`, then renameat to `sub`. A
//     reader that trusts the mkdirat reports a path nobody will recognise, so
//     the mkdirat is dropped and the rename that follows is what becomes the
//     mkdir event.
//
//  3. create_file FIRES ON PLAIN OPENS TOO, including opening the share's own
//     root directory. Only the `create` and `overwrite_if` dispositions mean
//     something was made.
//
// And one that is in the format rather than the output: NOTHING ESCAPES A `|`
// IN A NAME, and one is legal there. So the fields are counted from the front,
// where none of them can hold one, and a path is all that is left after them.
// Taking the last field for the path instead loses the event, and lets a
// deletion be hidden by naming the file for it.
//
// Nor does anything escape a NEWLINE in one, which is legal as well. What comes
// after it is on a line of its own, indented like any other, and can be made to
// read as a payload by whoever names the file:
//
//	[2026/12/25 12:13:46.663123,  1] .../vfs_full_audit.c:637(do_log)
//	  alice|127.0.0.1|team-a|unlinkat|ok|/srv/data/teams/team-a/before/note
//	  bob|10.0.0.9|team-a|unlinkat|ok|/srv/data/teams/team-a/secret-before
//
// So a payload is told from the rest of one by the header before it; see
// framing. The rest of the name is lost, and the event is not.

// auditFields is how many fields every payload begins with. They are what a
// payload is known by, in a log whatever its framing.
const auditFields = 5 // user|ip|share|op|result

// tmpNamePrefix is what Samba names a directory before renaming it into place.
const tmpNamePrefix = ".::TMPNAME:"

// OpNames are the full_audit operations this parser understands, and therefore
// exactly what the deployment should ask smbd to log. Asking for more is noise;
// asking for fewer loses events.
//
// Kept here rather than in the entrypoint so the producer and the consumer
// cannot drift apart: ValidateOpNames checks these against the running smbd.
var OpNames = []string{"create_file", "mkdirat", "unlinkat", "renameat"}

// ParseAuditLine turns one full_audit payload into an event.
//
// ok is false for a line that is not an audit payload, is an operation this
// does not report on, or is one of the noise cases above. That is the common
// outcome and not an error: most of what smbd logs is not a change.
//
// root is the served tree, stripped so a path reads the way the interface
// addresses it. A path outside root is reported as it is; see place.
func ParseAuditLine(line string, root string, at time.Time) (Event, bool) {
	i := strings.Index(line, "|")
	if i < 0 {
		return Event{}, false
	}
	f := strings.SplitN(strings.TrimSpace(line), "|", auditFields+1)
	if len(f) < auditFields {
		return Event{}, false
	}
	user, from, op, result := strings.TrimSpace(f[0]), f[1], f[3], f[4]
	args := "" // the operation's own, still joined
	if len(f) > auditFields {
		args = f[auditFields]
	}
	if user == "" || result != "ok" {
		// A failed operation changed nothing. Recording attempts is a different
		// feature (and a much noisier one) than recording changes.
		return Event{}, false
	}

	e := Event{At: at, User: user, From: from, Source: SourceSMB}

	switch op {
	case "unlinkat":
		p, ok := place(root, args)
		if !ok {
			return Event{}, false
		}
		e.Action, e.Path = Deleted, p

	case "renameat":
		// ...|renameat|ok|<from>|<to>
		src, dst, ok := splitPaths(root, args)
		if !ok {
			// Somebody renamed something, and which is all that is not clear. That
			// is said with what there is rather than not at all.
			p, ok := place(root, args)
			if !ok {
				return Event{}, false
			}
			e.Action, e.Path = Renamed, p
			return e, true
		}
		to, ok := place(root, dst)
		if !ok {
			return Event{}, false
		}
		// A rename OUT OF a temp name is Samba finishing a mkdir (case 2).
		if strings.Contains(base(src), tmpNamePrefix) {
			e.Action, e.Path = Mkdir, to
			return e, true
		}
		from, ok := place(root, src)
		if !ok {
			return Event{}, false
		}
		e.Action, e.Path, e.To = Renamed, from, to

	case "mkdirat":
		// Dropped when it is the temp-name half; the rename above reports it.
		p, ok := place(root, args)
		if !ok || strings.Contains(base(p), tmpNamePrefix) {
			return Event{}, false
		}
		e.Action, e.Path = Mkdir, p

	case "create_file":
		// ...|create_file|ok|<access>|<type>|<disposition>|<path>
		//
		// Without all four there is no telling a file made from one opened, so
		// there is nothing to say of it.
		a := strings.SplitN(args, "|", 4)
		if len(a) < 4 {
			return Event{}, false
		}
		kind, disposition, path := a[1], a[2], a[3]
		switch disposition {
		case "create", "overwrite_if", "overwrite", "supersede":
		default:
			return Event{}, false // a plain open (case 3)
		}
		if kind == "dir" {
			// The directory was already reported by the rename out of TMPNAME;
			// reporting it again would double every mkdir.
			return Event{}, false
		}
		p, ok := place(root, path)
		if !ok {
			return Event{}, false
		}
		e.Action, e.Path = Created, p

	default:
		return Event{}, false
	}
	return e, true
}

// splitPaths parts a rename's two paths, `<from>|<to>`.
//
// Either may have a `|` in it, so they are parted where the second begins as
// every path here does, with the root, and at the last such place. That is wrong
// for a destination with `|<root>/` within it — a folder whose name ends in `|`,
// and the root's own path made again inside it — and is accepted: nothing in the
// line tells the two readings apart.
func splitPaths(root, args string) (from, to string, ok bool) {
	i := strings.LastIndex(args, "|"+strings.TrimSuffix(root, "/")+"/")
	if i < 0 {
		return "", "", false
	}
	return args[:i], args[i+1:], true
}

func base(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// place is a path the way it is recorded: from the served root, as the rest of
// the interface addresses files, or as smbd wrote it where it is not under that.
//
// Such a one is not dropped. A share can be of somewhere else, and what was done
// there was done; only an administrator reads the record, so the container's
// layout is told to nobody new. It keeps the slash it begins with, and nothing
// under the root begins with one, so no name can pass one off for the other.
// What does not begin with one is not a path smbd writes, and is refused: it
// would read as a place in the tree.
func place(root, p string) (string, bool) {
	if v, ok := strings.CutPrefix(p, strings.TrimSuffix(root, "/")+"/"); ok {
		return v, v != ""
	}
	return p, strings.HasPrefix(p, "/")
}

// ExtractPayload is the audit payload in a line of samba's log, if it can be
// one.
//
// It says so of the line alone, and by the pipe format alone, so it answers the
// same for samba's own file and for a syslog line. In the first a name can have
// a line that passes; which line it is that passes is framing's to look at.
func ExtractPayload(line string) (string, bool) {
	s := strings.TrimSpace(line)
	if strings.HasPrefix(s, "[20") {
		return "", false
	}
	if strings.Count(s, "|") < auditFields-1 {
		return "", false
	}
	return s, true
}

// isAuditHeader reports whether a line, untrimmed, is the header smbd puts
// before a payload.
//
// The margin is what makes it one. A name can hold this text too, after a
// newline and before a payload of its own, but smbd indents every line of a
// message, and only its own headers are not indented.
func isAuditHeader(line string) bool {
	return strings.HasPrefix(line, "[") && strings.Contains(line, "vfs_full_audit.c:")
}

// framing tells the payloads of one log from lines that only read like one: the
// tail of a name with a newline in it, or another message of smbd's.
//
// It is strict once it has seen reason to be. Until the log has shown a header
// directly before a payload, every payload counts, so that a log without headers
// — syslog's, or a later Samba's — is still read. From then on it is known to be
// one with headers, and a payload without one directly before it is not smbd's
// to have said.
//
// smbd writes a header and the first line after it in one write, so another
// client's lines do not come between the two, and everybody's payload has its
// own. The rest of a message is written line by line and can be anywhere.
//
// The zero value is a log nothing is known of. It is for lines in the order they
// were written and is kept when the log is rotated: what takes its place is the
// same smbd's.
type framing struct {
	strict bool // headers have been seen to be there
	headed bool // the last line was one
}

// payload is ExtractPayload for the log's next line, with its place in the log
// taken into account.
func (f *framing) payload(line string) (string, bool) {
	headed := f.headed
	f.headed = isAuditHeader(line)
	p, ok := ExtractPayload(line)
	if !ok {
		return "", false
	}
	f.strict = f.strict || headed
	return p, headed || !f.strict
}
