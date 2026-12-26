package chalkctl

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/version"
)

// bundleLines is how many of the last entries of a journal the archive holds without --lines.
const bundleLines = 5000

// bundleSilence is how long a node may send nothing during a read before debug-bundle ends it. It
// limits the silence and not the whole read, so a long journal is taken whole over a slow
// connection. A status is written only once it is read, so it limits the whole read of that.
const bundleSilence = time.Minute

// bundleRuns are the runs of the base diagnostics whose defaults show too little.
var bundleRuns = map[string][]map[string]string{
	"routes":   {{"family": "inet", "table": "all"}, {"family": "inet6", "table": "all"}},
	"ip-rules": {{"family": "inet"}, {"family": "inet6"}},
}

// bundleFirewall is the only diagnostic of operators that the archive holds.
const bundleFirewall = "nft-ruleset"

type debugBundleFlags struct {
	node  nodeFlags
	out   string
	lines uint32
}

func (a *app) debugBundleCommand() *cobra.Command {
	var f debugBundleFlags
	cmd := a.command(&cobra.Command{
		Use:         "debug-bundle [<node>]",
		Short:       "Collect the status, logs and network state of a node or of every node into an archive",
		Long:        debugBundleLong,
		Example:     debugBundleExample,
		Args:        cli.RangeArgs(0, 1),
		Annotations: flavor.Meta{Credentials: flavor.Reader}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.debugBundle(ctx, f, pos) })
	fs := cmd.Flags()
	f.node.RegisterClient(fs)
	fs.StringVar(&f.out, "out", "", "new file to write the archive to (default chalkos-debug-<cluster>-<time>.tar.gz in the current directory, with the node's name when one is given)")
	fs.Uint32VarP(&f.lines, "lines", "n", bundleLines, "how many of the boot's last entries to take of each journal, 0 for the whole boot")
	return cmd
}

// debugBundle reads the nodes concurrently and writes what they answered to one archive. A node or
// a read that fails is named in the archive and holds back none of the others.
//
// The archive leaves the cluster's hands, so it holds only what a reader may read, whatever the
// credentials allow, and the firewall. GetConfig is not among it: its documents hash the Secret
// values, and even without the hashes the config version in the status confirms a guess of one.
func (a *app) debugBundle(ctx context.Context, f debugBundleFlags, pos []string) error {
	one := ""
	if len(pos) == 1 {
		one = pos[0]
	}
	s, err := a.reach(ctx, f.node, one, true)
	if err != nil {
		return err
	}
	names := []string{one}
	if one == "" {
		if err := s.cluster.RequireNodes("debug-bundle without a node"); err != nil {
			return err
		}
		names = s.cluster.NodeNames()
	}
	now := time.Now().UTC()
	name := strings.Join(slices.DeleteFunc([]string{"chalkos-debug", s.cluster.name, one, now.Format("20060102T150405Z")}, func(p string) bool { return p == "" }), "-")
	out := cmp.Or(f.out, name+".tar.gz")
	// Reading the nodes can take minutes, so the file is created and removed again before, to refuse
	// one that cannot be written.
	if _, err := os.Lstat(out); err == nil {
		return fmt.Errorf("%s exists; --out names a new file", out)
	}
	if err := atomicfile.WriteNew(out, nil, 0o600); err != nil {
		return err
	}
	if err := os.Remove(out); err != nil {
		return err
	}

	local := s.withoutDirectories()
	bundles, errs := make([]*nodeBundle, len(names)), make([]error, len(names))
	var wg sync.WaitGroup
	for i, node := range names {
		wg.Go(func() {
			t, err := s.target(node)
			if err != nil {
				errs[i] = err
				return
			}
			errs[i] = callNode(t, func(conn *client.Conn) error {
				bundles[i], err = a.readBundle(ctx, t, conn, local, f.lines)
				return err
			})
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if one != "" && errs[0] != nil {
		return errs[0]
	}

	files := map[string][]byte{}
	index := bundleIndex{Cluster: s.cluster.name, Chalkctl: cmp.Or(a.release, version.Version), Collected: now.Format(time.RFC3339), Nodes: map[string]bundleNode{}}
	for i, node := range names {
		if errs[i] != nil {
			err := flavor.Unnamed(node, errs[i])
			fmt.Fprintf(a.stderr, "chalkctl: %s is left out: %v\n", node, err)
			index.Nodes[node] = bundleNode{Error: local.Replace(err.Error())}
			continue
		}
		b := bundles[i]
		entry := bundleNode{Missing: map[string]string{}}
		for _, file := range slices.Sorted(maps.Keys(b.missing)) {
			fmt.Fprintf(a.stderr, "chalkctl: warning: %s: %s: %s\n", node, file, b.missing[file])
			entry.Missing[file] = local.Replace(b.missing[file])
		}
		if b.stopped != nil {
			fmt.Fprintf(a.stderr, "chalkctl: %s stopped answering, so the rest of it is left out: %v\n", node, b.stopped)
			entry.Error = "stopped answering: " + local.Replace(b.stopped.Error())
		}
		index.Nodes[node] = entry
		for file, data := range b.files {
			files[path.Join(node, file)] = data
		}
	}
	if len(files) == 0 {
		return errors.New("nothing could be read from any node, so there is no archive")
	}
	var buf bytes.Buffer
	if err := flavor.WriteJSON(&buf, index); err != nil {
		return err
	}
	files["bundle.json"] = buf.Bytes()
	data, err := archive(name, now, files)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteNew(out, data, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "wrote %s; read it before you share it: it holds addresses, host names and what the nodes' services logged\n", out)
	return nil
}

// withoutDirectories returns the replacer that takes the directories off the names of the user's
// own files, the client file and the cluster files. The archive names them without, because a
// directory often holds the user's login name.
func (s nodeSet) withoutDirectories() *strings.Replacer {
	files := []string{s.creds.configPath}
	if !s.cluster.Partial() {
		files = append(files, s.cluster.docs.Files()...)
	}
	var pairs []string
	for _, file := range files {
		if dir, base := filepath.Split(file); dir != "" {
			pairs = append(pairs, file, base)
		}
	}
	return strings.NewReplacer(pairs...)
}

// bundleIndex is the archive's bundle.json.
type bundleIndex struct {
	Cluster   string                `json:"cluster"`
	Chalkctl  string                `json:"chalkctl"`
	Collected string                `json:"collected"`
	Nodes     map[string]bundleNode `json:"nodes"`
}

// bundleNode says what the archive lacks of a node.
type bundleNode struct {
	// Error is why the archive has nothing of the node, or nothing from after the node stopped
	// answering.
	Error string `json:"error,omitempty"`
	// Missing has the files that lack something, each with the reason. The archive still holds what
	// could be read of such a file.
	Missing map[string]string `json:"missing,omitempty"`
}

// nodeBundle is what debug-bundle read from one node.
type nodeBundle struct {
	// files are the archive's files of the node, by their path below its directory.
	files map[string][]byte
	// missing has the files that lack something, each with the reason, which can name the user's own
	// files.
	missing map[string]string
	// stopped is set once the node no longer answers. Nothing more is then read from it.
	stopped error
}

// readBundle reads the node t over conn, at most the last lines entries of each journal. local takes
// the directories off the user's own files that the node's status names. It returns an error only if
// the node gives no answer at all.
func (a *app) readBundle(ctx context.Context, t *target, conn *client.Conn, local *strings.Replacer, lines uint32) (*nodeBundle, error) {
	b := &nodeBundle{files: map[string][]byte{}, missing: map[string]string{}}
	// ask runs one read, which writes to w, and reports whether it succeeded. A read that ended
	// without an answer may have been too slow for a node that still answers others, so Info
	// decides whether the node is read further.
	ask := func(file string, silence time.Duration, w io.Writer, read func(ctx context.Context, w io.Writer) error) bool {
		if b.stopped != nil {
			return false
		}
		err := untilSilent(ctx, silence, w, read)
		if err == nil {
			return true
		}
		b.missing[file] = client.Describe(err, t.hints()).Error()
		if !client.FromNode(err) {
			err := untilSilent(ctx, bundleSilence, io.Discard, func(ctx context.Context, _ io.Writer) error {
				_, err := conn.Info(ctx, &nodev1.InfoRequest{})
				return err
			})
			if err != nil && !client.FromNode(err) {
				b.stopped = client.Describe(err, t.hints())
			}
		}
		return false
	}
	// add adds the file that read writes, also when read fails after it wrote something.
	add := func(file string, silence time.Duration, read func(ctx context.Context, w io.Writer) error) {
		var buf bytes.Buffer
		if ask(file, silence, &buf, read) || buf.Len() > 0 {
			b.files[file] = buf.Bytes()
		}
	}

	var st *statusRead
	add("status.txt", bundleSilence, func(ctx context.Context, w io.Writer) error {
		var incomplete error
		if st, incomplete = a.readStatus(ctx, t, conn, pki.RoleReader); st == nil {
			return incomplete
		}
		if incomplete != nil {
			incomplete = fmt.Errorf("info unknown: %w", incomplete)
		} else {
			incomplete = st.incomplete()
		}
		// The error of the flavor's section can name the client file.
		if section := st.options.Flavor; section != nil && section.Err != nil {
			section.Err = errors.New(local.Replace(section.Err.Error()))
		}
		// The lines that compare the node with the cluster files quote those files and name image
		// directories. The summary line still says what differs.
		node := *st
		node.options.Fleet = nil
		if err := node.write(w); err != nil {
			return err
		}
		return incomplete
	})
	// status.json is the same read.
	if reason, ok := b.missing["status.txt"]; ok {
		b.missing["status.json"] = reason
	}
	journal := func(file, unit string) {
		add(file, bundleSilence, func(ctx context.Context, w io.Writer) error {
			stream, err := conn.Logs(ctx, &nodev1.LogsRequest{Unit: unit, Lines: lines})
			if err != nil {
				return err
			}
			defer stream.Close()
			// Each entry has to reach w at once, because w ends the read once it gets nothing.
			return writeLogs(stream, w, true)
		})
	}
	if st != nil {
		// This asks the node for nothing, so the archive has it also when the node stopped answering.
		var buf bytes.Buffer
		s, err := st.json()
		if err == nil {
			err = flavor.WriteJSON(&buf, s)
		}
		if err != nil {
			b.missing["status.json"] = err.Error()
		} else {
			b.files["status.json"] = buf.Bytes()
		}
		// The end of the node's journal may no longer reach back to when a unit failed.
		for _, unit := range st.status.GetFailedUnits() {
			journal(path.Join("journal", path.Base(unit)+".log"), unit)
		}
	}
	journal("journal.log", "")

	var listed *nodev1.DiagnosticsResponse
	ask("diagnostics", bundleSilence, io.Discard, func(ctx context.Context, _ io.Writer) (err error) {
		listed, err = conn.Diagnostics(ctx, &nodev1.DiagnosticsRequest{})
		return err
	})
	for _, d := range listed.GetDiagnostics() {
		// A diagnostic may print nothing until its own timeout.
		own, _ := time.ParseDuration(d.Timeout)
		for _, args := range bundleRunsOf(d) {
			file := path.Join("diagnostics", path.Base(d.Name))
			// No diagnostic's own name has a dot.
			if family := args["family"]; family != "" {
				file += "." + family
			}
			add(file+".txt", own+bundleSilence, func(ctx context.Context, w io.Writer) error {
				return runDiagnostic(ctx, conn, d.Name, args, w, w)
			})
		}
	}
	if len(b.files) == 0 && b.stopped != nil {
		return nil, b.stopped
	}
	return b, nil
}

// untilSilent runs read and ends its context once read has written nothing to w for limit.
func untilSilent(ctx context.Context, limit time.Duration, w io.Writer, read func(ctx context.Context, w io.Writer) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	silent := fmt.Errorf("the node sent nothing for %v", limit)
	timer := time.AfterFunc(limit, func() { cancel(silent) })
	defer timer.Stop()
	err := read(ctx, &timedWriter{w, timer, limit})
	if err != nil && context.Cause(ctx) == silent {
		return silent
	}
	return err
}

// timedWriter is a writer that starts timer again with each write.
type timedWriter struct {
	io.Writer
	timer *time.Timer
	limit time.Duration
}

func (w *timedWriter) Write(p []byte) (int, error) {
	w.timer.Reset(w.limit)
	return w.Writer.Write(p)
}

// bundleRunsOf returns the arguments of each run of d that the archive takes. There is none for a
// diagnostic that a reader may not run, except the firewall, or that requires an argument.
func bundleRunsOf(d *nodev1.Diagnostic) []map[string]string {
	if d.Role != string(pki.RoleReader) && !(d.Name == bundleFirewall && d.Role == string(pki.RoleOperator)) {
		return nil
	}
	if runs, ok := bundleRuns[d.Name]; ok {
		return runs
	}
	if slices.ContainsFunc(d.Parameters, func(p *nodev1.DiagnosticParameter) bool { return !p.Optional }) {
		return nil
	}
	return []map[string]string{nil}
}

// archive returns a gzipped tar of files, by path, in one directory called dir.
func archive(dir string, at time.Time, files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := tw.WriteHeader(&tar.Header{Name: path.Join(dir, name), Mode: 0o600, Size: int64(len(files[name])), ModTime: at}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(files[name]); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
