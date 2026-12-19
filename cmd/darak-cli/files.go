package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// remote is a path on the server as somebody types one. `me` is their own folder,
// which only the server can say the name of. Not `~`: a shell makes that the home
// of this machine before it is ever seen here, and there is nothing else called
// `me` at the top.
func remote(ctx context.Context, c *client, v string) (string, error) {
	clean := strings.Trim(path.Clean("/"+v), "/")
	top, rest, _ := strings.Cut(clean, "/")
	switch top {
	case "me":
		who, err := c.whoami(ctx)
		if err != nil {
			return "", err
		}
		return strings.TrimSuffix("homes/"+who.User+"/"+rest, "/"), nil
	case "homes", "teams":
		return clean, nil
	}
	return "", errUsage("teams/… 나 me/… 로 시작하는 경로를 적어 주세요. me 는 내 폴더입니다: " + v)
}

func ls(ctx context.Context, e *env, c *client, args []string) error {
	var long bool
	rest, err := flags(args, map[string]*bool{"l": &long}, nil)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		fmt.Fprint(e.out, "me/\nteams/\n")
		return nil
	}
	for i, v := range rest {
		p, err := remote(ctx, c, v)
		if err != nil {
			return err
		}
		list, _, err := c.list(ctx, p)
		if err != nil {
			return fmt.Errorf("%s: %w", v, err)
		}
		if len(rest) > 1 {
			if i > 0 {
				fmt.Fprintln(e.out)
			}
			fmt.Fprintln(e.out, v+":")
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		for _, f := range list {
			name := printable(f.Name)
			if f.Dir {
				name += "/"
			}
			if !long {
				fmt.Fprintln(e.out, name)
				continue
			}
			size := strconv.FormatInt(f.Size, 10)
			if f.Dir {
				size = "-"
			}
			fmt.Fprintf(e.out, "%14s  %s  %s\n", size, f.ModTime.Local().Format("2006-01-02 15:04"), name)
		}
	}
	return nil
}

// printable is a name as it may be put on a terminal: whoever named a file does
// not get to move somebody's cursor with it.
func printable(v string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r >= 0x80 && r < 0xa0 {
			return '?'
		}
		return r
	}, v)
}

func get(ctx context.Context, e *env, c *client, args []string) error {
	var force bool
	rest, err := flags(args, map[string]*bool{"f": &force}, nil)
	if err != nil {
		return err
	}
	if len(rest) < 1 || len(rest) > 2 {
		return errUsage("get <경로> [파일]")
	}
	p, err := remote(ctx, c, rest[0])
	if err != nil {
		return err
	}
	to := path.Base(p)
	if len(rest) == 2 {
		to = rest[1]
	}
	if to != "-" {
		if st, err := os.Stat(to); err == nil && st.IsDir() {
			to = filepath.Join(to, path.Base(p))
		}
		if _, err := os.Stat(to); err == nil && !force {
			return fmt.Errorf("%s 이 이미 있습니다. 덮어쓰려면 -f", to)
		}
	}

	res, err := c.ask(ctx, http.MethodGet, at("/api/files/", p), nil, -1)
	if err != nil {
		return fmt.Errorf("%s: %w", rest[0], err)
	}
	defer res.Body.Close()
	if res.Header.Get("ETag") == "" {
		return fmt.Errorf("%s: 폴더입니다. 폴더째 받으려면 rclone 을 쓰세요", rest[0])
	}
	if to == "-" {
		_, err := io.Copy(e.out, res.Body)
		return err
	}

	// Beside it and then in its place, so that what is there under its name is the
	// whole file or is not there.
	f, err := os.CreateTemp(filepath.Dir(to), ".darak-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, res.Body)
	if err == nil && res.ContentLength >= 0 && n != res.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		f.Close()
		return fmt.Errorf("%s: 받다가 끊겼습니다: %w", rest[0], err)
	}
	// CreateTemp's is nobody's but ours; a file somebody downloads is made as any
	// other is.
	if err := f.Chmod(0o666 &^ umask()); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), to)
}

func put(ctx context.Context, e *env, c *client, args []string) error {
	rest, err := flags(args, nil, nil)
	if err != nil {
		return err
	}
	if len(rest) != 2 {
		return errUsage("put <파일> <경로>")
	}
	from, to := rest[0], rest[1]
	into := strings.HasSuffix(to, "/")
	p, err := remote(ctx, c, to)
	if err != nil {
		return err
	}

	var (
		src  io.Reader = e.in
		size int64     = -1
	)
	if from != "-" {
		f, err := os.Open(from)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if st.IsDir() {
			return fmt.Errorf("%s: 폴더입니다. 폴더째 올리려면 rclone 을 쓰세요", from)
		}
		src, size = f, st.Size()
		if size == 0 {
			src = http.NoBody // a body of nothing is otherwise one of unknown length
		}
	} else if into {
		return errUsage("표준 입력을 올릴 때는 파일 이름까지 적어 주세요")
	}
	// Onto a folder is into it, whether or not it was written with its slash: the
	// other reading is a file where a folder is.
	if !into && from != "-" {
		if _, dir, err := c.list(ctx, p); err == nil && dir {
			into = true
		}
	}
	if into {
		p = path.Join(p, filepath.Base(from))
	}
	res, err := c.ask(ctx, http.MethodPut, at("/api/files/", p), src, size)
	if err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	return res.Body.Close()
}

func mkdir(ctx context.Context, e *env, c *client, args []string) error {
	return each(ctx, c, args, "mkdir <경로>", func(p string) error { return c.tell(ctx, http.MethodPost, at("/api/dirs/", p), nil, nil) })
}

func rm(ctx context.Context, e *env, c *client, args []string) error {
	return each(ctx, c, args, "rm <경로>...", func(p string) error { return c.tell(ctx, http.MethodDelete, at("/api/files/", p), nil, nil) })
}

// each does one thing to every path, and goes on past one that fails: the rest
// were asked for too. What failed is said.
func each(ctx context.Context, c *client, args []string, how string, do func(p string) error) error {
	rest, err := flags(args, nil, nil)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return errUsage(how)
	}
	var failed []error
	for _, v := range rest {
		p, err := remote(ctx, c, v)
		if err == nil {
			err = do(p)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", v, err))
		}
	}
	return errors.Join(failed...)
}

// mv renames, moves, or both. The server has a route for each and neither does
// the other's, so both is two steps; if the second fails the first is put back.
func mv(ctx context.Context, e *env, c *client, args []string) error {
	rest, err := flags(args, nil, nil)
	if err != nil {
		return err
	}
	if len(rest) != 2 {
		return errUsage("mv <경로> <경로>")
	}
	from, err := remote(ctx, c, rest[0])
	if err != nil {
		return err
	}
	to, err := remote(ctx, c, rest[1])
	if err != nil {
		return err
	}
	if _, dir, err := c.list(ctx, to); err == nil && dir {
		to = path.Join(to, path.Base(from))
	} else if strings.HasSuffix(rest[1], "/") {
		return fmt.Errorf("%s: 없는 폴더입니다", rest[1])
	}
	if from == to {
		return nil
	}

	rename := func(p, name string) error {
		return c.tell(ctx, http.MethodPost, at("/api/rename/", p), map[string]string{"name": name}, nil)
	}
	move := func(p, dir string) error {
		return c.tell(ctx, http.MethodPost, at("/api/move/", p), map[string]string{"dir": dir}, nil)
	}
	fromDir, fromName, toDir, toName := path.Dir(from), path.Base(from), path.Dir(to), path.Base(to)
	switch {
	case fromDir == toDir:
		err = rename(from, toName)
	case fromName == toName:
		err = move(from, toDir)
	default:
		if err = rename(from, toName); err == nil {
			if err = move(path.Join(fromDir, toName), toDir); err != nil {
				if back := rename(path.Join(fromDir, toName), fromName); back != nil {
					return fmt.Errorf("%s: %w (이름만 %s 로 바뀌었습니다)", rest[0], err, toName)
				}
			}
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", rest[0], err)
	}
	return nil
}
