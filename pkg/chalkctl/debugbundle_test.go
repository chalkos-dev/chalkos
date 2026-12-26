package chalkctl

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/hook/v1/hookv1connect"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	imagecontract "github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/diagnostics"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// bundleDiagnostics declares diagnostics of each role with and without a required argument.
const bundleDiagnostics = `{
  "addresses": {"description": "Addresses.", "command": ["/nix/store/x/bin/ip", "address"], "role": "reader", "timeout": "10s"},
  "routes": {"description": "Routes.", "command": ["/nix/store/x/bin/ip", "-family", "{family}", "route", "show", "table", "{table}"],
    "parameters": {"family": {"type": "enum", "description": "Family.", "values": ["inet", "inet6"], "default": "inet"},
      "table": {"type": "pattern", "description": "Table.", "regex": "^(main|all)$", "default": "main"}},
    "role": "reader", "timeout": "10s"},
  "routes-inet": {"description": "An extension's own.", "command": ["/nix/store/x/bin/own"], "role": "reader", "timeout": "10s"},
  "route-get": {"description": "A route.", "command": ["/nix/store/x/bin/ip", "route", "get", "{address}"],
    "parameters": {"address": {"type": "address", "description": "Address."}}, "role": "reader", "timeout": "10s"},
  "nft-ruleset": {"description": "The firewall.", "command": ["/nix/store/x/bin/nft", "list", "ruleset"], "role": "operator", "timeout": "10s"},
  "leases": {"description": "Who is on the network.", "command": ["/nix/store/x/bin/leases"], "role": "operator", "timeout": "10s"},
  "dump": {"description": "Everything.", "command": ["/nix/store/x/bin/dump"], "role": "admin", "timeout": "10s"}}`

// bundledNode is n1 with a Secret in its config, bundleDiagnostics, status hooks and a failed unit.
// It answers Status and the hooks like cannedNode and Logs with a line that names the request. mu
// guards the fields after it.
type bundledNode struct {
	cannedNode
	mu *sync.Mutex
	// hooks are the names of the hooks it was asked for.
	hooks []string
	// refuses makes it refuse every hook, and its status lack the volumes, trial, boot and clock.
	refuses bool
}

func (n *bundledNode) Run(ctx context.Context, req *hookv1.RunRequest) (*hookv1.RunResponse, error) {
	n.mu.Lock()
	n.hooks = append(n.hooks, req.Hook)
	refuses := n.refuses
	n.mu.Unlock()
	if refuses {
		return nil, connect.NewError(connect.CodePermissionDenied, "the hook "+req.Hook+" needs the operator role")
	}
	return n.cannedNode.Run(ctx, req)
}

func (n *bundledNode) Status(context.Context, *nodev1.StatusRequest) (*nodev1.StatusResponse, error) {
	st := cannedStatus()
	st.FailedUnits = []string{"demo.service"}
	n.mu.Lock()
	defer n.mu.Unlock()
	st.TrialError = ""
	if n.refuses {
		st.Volumes, st.Errors = nil, []*nodev1.SectionError{{Section: "volumes", Message: "the table is unreadable"}}
		st.Trial, st.TrialError = nil, "the record is cut off"
		st.Boot, st.Time = &nodev1.BootStatus{Error: "no ESP"}, &nodev1.TimeStatus{Error: "no chrony"}
	}
	return st, nil
}

func (n *bundledNode) Logs(_ context.Context, req *nodev1.LogsRequest, stream nodev1connect.NodeServiceLogsServerStream) error {
	return stream.Send(&nodev1.LogsResponse{Line: fmt.Sprintf("the last %d of %q", req.Lines, req.Unit)})
}

const bundleSecret = "correct-horse"

// bundledNodeAt serves a bundledNode, whose diagnostics f runs, and returns its address and the node.
func bundledNodeAt(t *testing.T, ta *testApp, f *fakeDiagnose) (string, *bundledNode) {
	t.Helper()
	s, _ := installedNode(t, ta, nil)
	docs, err := config.Parse(strings.NewReader("apiVersion: chalkos.dev/v1alpha1\nkind: Secret\nmetadata: {name: hub}\nspec: {data: {token: " + bundleSecret + "}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	version, err := config.Hash(docs)
	if err != nil {
		t.Fatal(err)
	}
	identity, _ := json.Marshal(ta.identity(t))
	if err := slot.Write(slotOf(t, s), slot.Stored{Delivered: docs, Documents: docs, Version: version, Identity: identity}); err != nil {
		t.Fatal(err)
	}
	sdktest.WriteContract(t, s, imagecontract.DiagnosticsFile, bundleDiagnostics)
	sdktest.WriteContract(t, s, hook.TableFile, hookTableOf(t))
	sdktest.WriteContract(t, s, orchestration.File, statusOrchestration)
	s.Diagnose = f
	addr := ta.startNode(t, s)

	n := &bundledNode{cannedNode: cannedNode{s: s, flavor: secretstest.Flavor}, mu: &ta.mu}
	server := connect.NewServer()
	nodev1connect.RegisterNodeServiceHandler(server, n)
	hookv1connect.RegisterHookServiceHandler(server, n)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	canned := []string{nodev1connect.NodeServiceInfoProcedure, nodev1connect.NodeServiceStatusProcedure, nodev1connect.NodeServiceLogsProcedure, hookv1connect.HookServiceRunProcedure}
	ta.setWrap(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slices.Contains(canned, r.URL.Path) {
				mux.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	return addr, n
}

// readArchive returns the files of a debug bundle by their path below its directory. It fails for a
// file outside that directory, or one that others may read once it is unpacked.
func readArchive(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	files, top := map[string]string{}, ""
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		dir, name, _ := strings.Cut(h.Name, "/")
		top = cmp.Or(top, dir)
		if dir != top || !strings.HasPrefix(dir, "chalkos-debug-lab") || !filepath.IsLocal(name) || h.Typeflag != tar.TypeReg || h.Mode != 0o600 || h.Uname != "" {
			t.Errorf("the archive has the entry %+v", h)
		}
		files[name] = string(content)
	}
}

// The archive holds the node's status, journal and network state. With the secrets file, which
// counts as an admin, it still asks only for what a reader may read and for the firewall, and holds
// neither a Secret value, its hash nor a key. Nor does it say where the user keeps the cluster files,
// which chalkctl status does for an image directory it cannot read.
func TestDebugBundleHoldsNoSecret(t *testing.T) {
	ta := newTestApp(t)
	f := &fakeDiagnose{stdout: "printed\n"}
	addr, node := bundledNodeAt(t, ta, f)
	if err := os.Remove(filepath.Join(ta.dir, "images", "test-metal", "metadata.json")); err != nil {
		t.Fatal(err)
	}
	if err := ta.run(context.Background(), ta.args([]string{"status", "n1"}, addr)); err != nil || !strings.Contains(ta.stdout.String(), ta.dir) {
		t.Fatalf("status of a node whose image directory cannot be read: %v\n%s", err, ta.stdout)
	}
	ta.mu.Lock()
	ta.requests, node.hooks = nil, nil
	ta.mu.Unlock()
	out := filepath.Join(ta.dir, "n1.tar.gz")
	if err := ta.run(context.Background(), ta.args([]string{"debug-bundle", "n1", "--out", out}, addr)); err != nil {
		t.Fatal(err)
	}
	files := readArchive(t, out)
	want := []string{"bundle.json", "n1/diagnostics/addresses.txt", "n1/diagnostics/nft-ruleset.txt", "n1/diagnostics/routes-inet.txt",
		"n1/diagnostics/routes.inet.txt", "n1/diagnostics/routes.inet6.txt", "n1/journal.log", "n1/journal/demo.service.log", "n1/status.json", "n1/status.txt"}
	if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, want) {
		t.Errorf("the archive holds %q, want %q", got, want)
	}
	if got := files["n1/journal.log"] + files["n1/journal/demo.service.log"]; got != "the last 5000 of \"\"\nthe last 5000 of \"demo.service\"\n" {
		t.Errorf("journals = %q", got)
	}
	if !strings.Contains(files["n1/status.txt"], "failed unit demo.service") || !strings.Contains(files["n1/status.txt"], "fixture: answering on n1") {
		t.Errorf("status.txt:\n%s", files["n1/status.txt"])
	}

	ta.mu.Lock()
	asked, hooks := slices.Sorted(maps.Keys(ta.requests)), slices.Clone(node.hooks)
	ta.mu.Unlock()
	if want := []string{"Contract", "Diagnostics", "Info", "Logs", "Run", "RunDiagnostic", "Status"}; !slices.Equal(asked, want) {
		t.Errorf("debug-bundle calls %q, want %q", asked, want)
	}
	if want := []string{"status"}; !slices.Equal(hooks, want) {
		t.Errorf("debug-bundle runs the hooks %q, want %q", hooks, want)
	}
	var commands []string
	for _, diagnostic := range f.recorded() {
		commands = append(commands, strings.Join(diagnostic.Argv[1:], " "))
	}
	slices.Sort(commands)
	if want := []string{"", "-family inet route show table all", "-family inet6 route show table all", "address", "list ruleset"}; !slices.Equal(commands, want) {
		t.Errorf("the diagnostics run %q, want %q", commands, want)
	}
	for name, content := range files {
		for _, v := range []string{bundleSecret, fmt.Sprintf("%x", sha256.Sum256([]byte(bundleSecret))), "PRIVATE KEY", base64.StdEncoding.EncodeToString(ta.secrets.RecoverySecret), ta.dir} {
			if strings.Contains(content, v) {
				t.Errorf("%s holds %q", name, v)
			}
		}
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the archive's mode is %v, want 0600", info.Mode())
	}
}

// An archive that cannot be created is refused before a node is asked for anything.
func TestDebugBundleRefusesItsFile(t *testing.T) {
	ta := newTestApp(t)
	addr, _ := bundledNodeAt(t, ta, &fakeDiagnose{})
	existing := filepath.Join(ta.dir, "n1.tar.gz")
	writeFile(t, existing, "kept")
	wants := map[string]string{existing: "exists", filepath.Join(ta.dir, "missing", "n1.tar.gz"): "no such file or directory"}
	// Root may write to a read-only directory.
	if os.Geteuid() != 0 {
		readOnly := t.TempDir()
		if err := os.Chmod(readOnly, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(readOnly, 0o755) })
		wants[filepath.Join(readOnly, "n1.tar.gz")] = "permission denied"
	}
	for out, want := range wants {
		if err := ta.run(context.Background(), ta.args([]string{"debug-bundle", "n1", "--out", out}, addr)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--out %s: %v, want %q", out, err, want)
		}
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != "kept" {
		t.Errorf("the existing file holds %q, %v", data, err)
	}
	if len(ta.requests) > 0 {
		t.Errorf("the node was asked for %v", slices.Sorted(maps.Keys(ta.requests)))
	}
}

// What a reader may not read is named with its reason, and a read that fails keeps what it printed.
// The reasons name the client file, but no file of the archive names the directory it is in, also not
// one whose name JSON escapes.
func TestDebugBundleNamesWhatIsMissing(t *testing.T) {
	ta := newTestApp(t)
	addr, node := bundledNodeAt(t, ta, &fakeDiagnose{stdout: "printed\n", stderr: "the reason\n", exit: diagnostics.Exit{Code: 1}})
	node.refuses = true
	out := filepath.Join(ta.dir, "n1.tar.gz")
	home := filepath.Join(ta.dir, `the "home" of alice`)
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	reader := filepath.Join(home, "alice.json")
	if err := os.Rename(ta.writeConfig(t, "alice", pki.RoleReader, 24*time.Hour, time.Now()), reader); err != nil {
		t.Fatal(err)
	}
	if err := ta.run(context.Background(), ta.args([]string{"debug-bundle", "n1", "--client", reader, "--lines", "7", "--out", out}, addr)); err != nil {
		t.Fatal(err)
	}
	files := readArchive(t, out)
	var index bundleIndex
	if err := json.Unmarshal([]byte(files["bundle.json"]), &index); err != nil {
		t.Fatal(err)
	}
	missing := index.Nodes["n1"].Missing
	refusal := "the hook status needs the operator role; the client file alice.json grants the reader role"
	for _, name := range []string{"status.txt", "status.json"} {
		if got, want := missing[name], "volumes unknown: the table is unreadable; trial record unknown: the record is cut off; boot unknown: no ESP; clock unknown: no chrony; chalktest unknown: "+refusal; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
		if !strings.Contains(files["n1/"+name], refusal) {
			t.Errorf("%s does not hold %q:\n%s", name, refusal, files["n1/"+name])
		}
	}
	for name, content := range files {
		if strings.Contains(content, ta.dir) || strings.Contains(content, "of alice") {
			t.Errorf("%s holds %s:\n%s", name, ta.dir, content)
		}
	}
	if got := files["n1/journal.log"]; got != "the last 7 of \"\"\n" {
		t.Errorf("journal.log = %q", got)
	}
	if got, want := missing["diagnostics/nft-ruleset.txt"], "the diagnostic nft-ruleset needs the operator role; the client file alice.json grants the reader role"; got != want {
		t.Errorf("nft-ruleset: %q, want %q", got, want)
	}
	if !strings.Contains(ta.stderr.String(), "n1: diagnostics/nft-ruleset.txt: the diagnostic nft-ruleset needs the operator role; the client file "+reader) {
		t.Errorf("stderr:\n%s", ta.stderr)
	}
	if got := missing["diagnostics/addresses.txt"]; got != "addresses exited with status 1" || files["n1/diagnostics/addresses.txt"] != "printed\nthe reason\n" {
		t.Errorf("addresses: %q, file %q", got, files["n1/diagnostics/addresses.txt"])
	}
	if _, ok := files["n1/diagnostics/nft-ruleset.txt"]; ok {
		t.Error("the archive holds an empty nft-ruleset")
	}
}

// Without a node, the archive holds every node that answers and names the others, each with its own
// error. The command fails when none answers, with the node's own error if it names one, and writes
// no file.
func TestDebugBundleOfACluster(t *testing.T) {
	ta := newTestApp(t)
	addr, _ := bundledNodeAt(t, ta, &fakeDiagnose{})
	// n2 takes a connection and ends it before the TLS handshake.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	writeFile(t, ta.fleetFile, testFleetYAML+"    n2: {address: \""+l.Addr().String()+"\", files: [nodes/n1.yaml]}\n    n3: {files: [nodes/n1.yaml]}\n    n4: {address: \""+unreachableAddress+"\", files: [nodes/n1.yaml]}\n")
	out := filepath.Join(ta.dir, "lab.tar.gz")
	args := []string{"debug-bundle", "--file", ta.fleetFile, "--out", out}
	if err := ta.run(context.Background(), append(slices.Clone(args), "--address", "n1="+unreachableAddress)); err == nil || !strings.Contains(err.Error(), "nothing could be read from any node") {
		t.Errorf("without a node that answers: %v", err)
	}
	if err := ta.run(context.Background(), append(slices.Clone(args), "n1", "--address", "n1="+unreachableAddress)); err == nil || !strings.Contains(err.Error(), unreachableAddress+" (from --address)") {
		t.Errorf("a node that does not answer: %v", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without a node that answers, the archive: %v", err)
	}
	ta.stderr.Reset()
	if err := ta.run(context.Background(), append(slices.Clone(args), "--address", "n1="+addr)); err != nil {
		t.Fatal(err)
	}
	files := readArchive(t, out)
	var index bundleIndex
	if err := json.Unmarshal([]byte(files["bundle.json"]), &index); err != nil {
		t.Fatal(err)
	}
	if index.Cluster != "lab" || index.Nodes["n1"].Error != "" || index.Nodes["n2"].Error == "" {
		t.Errorf("bundle.json = %+v", index)
	}
	if got, want := index.Nodes["n3"].Error, "the cluster files chalkos.yaml name no address of n3; pass --address"; got != want {
		t.Errorf("n3: %q, want %q", got, want)
	}
	if got := index.Nodes["n4"].Error; !strings.Contains(got, "(from the cluster files chalkos.yaml)") {
		t.Errorf("n4: %q", got)
	}
	if want := "chalkctl: n3 is left out: the cluster files " + ta.fleetFile + " name no address of n3"; !strings.Contains(ta.stderr.String(), want) {
		t.Errorf("stderr:\n%s\nwant %q", ta.stderr, want)
	}
	if files["n1/status.txt"] == "" || slices.ContainsFunc(slices.Collect(maps.Keys(files)), func(n string) bool { return n != "bundle.json" && !strings.HasPrefix(n, "n1/") }) {
		t.Errorf("the archive holds %q", slices.Sorted(maps.Keys(files)))
	}
}

// Ctrl-C ends the reads and leaves no file.
func TestDebugBundleInterrupted(t *testing.T) {
	ta := newTestApp(t)
	addr, _ := bundledNodeAt(t, ta, &fakeDiagnose{})
	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	ta.setWrap(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			interrupt()
			<-r.Context().Done()
		})
	})
	out := filepath.Join(ta.dir, "lab.tar.gz")
	if err := ta.run(ctx, ta.args([]string{"debug-bundle", "--out", out}, "n1="+addr)); !errors.Is(err, context.Canceled) {
		t.Errorf("interrupted: %v", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after an interrupt, the archive: %v", err)
	}
}

// slowNode is a node with a read that hangs. Without hook that is its journal, of which it sends 300
// entries a second apart and then nothing more. With hook it is its status hook. With gone it
// answers no Info after that. It counts the diagnostics it ran.
type slowNode struct {
	nodev1connect.UnimplementedNodeServiceHandler
	hookv1connect.UnimplementedHookServiceHandler
	hook, gone bool
	runs       *atomic.Int32
	// hung is set once it was asked for what hangs.
	hung *atomic.Bool
}

func (n slowNode) Status(context.Context, *nodev1.StatusRequest) (*nodev1.StatusResponse, error) {
	return &nodev1.StatusResponse{}, nil
}

func (n slowNode) Info(ctx context.Context, _ *nodev1.InfoRequest) (*nodev1.InfoResponse, error) {
	if n.gone && n.hung.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if n.hook {
		return &nodev1.InfoResponse{Flavor: "chalktest"}, nil
	}
	return &nodev1.InfoResponse{}, nil
}

func (n slowNode) Contract(context.Context, *nodev1.ContractRequest) (*nodev1.ContractResponse, error) {
	return &nodev1.ContractResponse{Orchestration: []byte(statusOrchestration)}, nil
}

func (n slowNode) Run(ctx context.Context, _ *hookv1.RunRequest) (*hookv1.RunResponse, error) {
	n.hung.Store(true)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (n slowNode) Logs(ctx context.Context, _ *nodev1.LogsRequest, stream nodev1connect.NodeServiceLogsServerStream) error {
	if n.hook {
		return stream.Send(&nodev1.LogsResponse{Line: "a line"})
	}
	n.hung.Store(true)
	for range 300 {
		time.Sleep(time.Second)
		if err := stream.Send(&nodev1.LogsResponse{Line: "a line"}); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func (n slowNode) Diagnostics(context.Context, *nodev1.DiagnosticsRequest) (*nodev1.DiagnosticsResponse, error) {
	return &nodev1.DiagnosticsResponse{Diagnostics: []*nodev1.Diagnostic{{Name: "addresses", Role: "reader", Timeout: "10s"}}}, nil
}

// slowDiagnostic is how long the diagnostic of slowNode takes, which is longer than bundleSilence
// and within its own timeout beyond that.
const slowDiagnostic = bundleSilence + 5*time.Second

func (n slowNode) RunDiagnostic(_ context.Context, _ *nodev1.RunDiagnosticRequest, stream nodev1connect.NodeServiceRunDiagnosticServerStream) error {
	n.runs.Add(1)
	time.Sleep(slowDiagnostic)
	return stream.Send(&nodev1.RunDiagnosticResponse{Output: &nodev1.RunDiagnosticResponse_Exit{Exit: &nodev1.DiagnosticExit{}}})
}

// A read that keeps coming, such as a long journal, is read for longer than bundleSilence. Once a
// read has stopped for that long, what it printed is kept and it is named as missing. The other
// reads go on if the node still answers Info, and else the node is given up instead of each read
// waiting as long.
func TestDebugBundleOfASlowNode(t *testing.T) {
	node := []string{"journal.log", "status.json", "status.txt"}
	for _, c := range []struct {
		hook, gone bool
		// hangs has the files of the read that hangs.
		hangs, files []string
		// took is how long the reads take before the one that hangs is ended.
		took time.Duration
	}{
		{false, false, []string{"journal.log"}, append([]string{"diagnostics/addresses.txt"}, node...), 300*time.Second + bundleSilence},
		{false, true, []string{"journal.log"}, node, 300*time.Second + bundleSilence},
		{true, false, []string{"status.json", "status.txt"}, append([]string{"diagnostics/addresses.txt"}, node...), bundleSilence},
		{true, true, []string{"status.json", "status.txt"}, []string{"status.json", "status.txt"}, bundleSilence},
	} {
		t.Run(fmt.Sprintf("%s,gone=%v", c.hangs[0], c.gone), func(t *testing.T) {
			ta := newTestApp(t)
			fleet, err := ta.loadAt(context.Background(), ta.fleetFile)
			if err != nil {
				t.Fatal(err)
			}
			testwait.Bubble(t, func(t *testing.T) {
				n := slowNode{hook: c.hook, gone: c.gone, runs: &atomic.Int32{}, hung: &atomic.Bool{}}
				server := connect.NewServer()
				nodev1connect.RegisterNodeServiceHandler(server, n)
				hookv1connect.RegisterHookServiceHandler(server, n)
				mux := http.NewServeMux()
				connecthttp.Mount(mux, server)
				conn := client.InProcess(mux)
				defer conn.Close()

				start := time.Now()
				b, err := ta.readBundle(t.Context(), &target{name: "n1", cluster: fleet, creds: &credentials{}}, conn, strings.NewReplacer(), bundleLines)
				if err != nil {
					t.Fatal(err)
				}
				if got := slices.Sorted(maps.Keys(b.files)); !slices.Equal(got, c.files) {
					t.Errorf("the archive holds %q, want %q", got, c.files)
				}
				if got := len(b.files["journal.log"]); !c.hook && got != 300*len("a line\n") {
					t.Errorf("the archive holds %d bytes of the journal", got)
				}
				if got := slices.Sorted(maps.Keys(b.missing)); !slices.Equal(got, c.hangs) {
					t.Errorf("missing = %q, want %q", b.missing, c.hangs)
				}
				for file, reason := range b.missing {
					if want := "the node sent nothing for 1m0s"; reason != want {
						t.Errorf("%s: %q, want %q", file, reason, want)
					}
				}
				if (b.stopped != nil) != c.gone {
					t.Errorf("stopped: %v", b.stopped)
				}
				runs, want := int32(1), c.took+slowDiagnostic
				if c.gone {
					runs, want = 0, c.took+bundleSilence
				}
				if got := n.runs.Load(); got != runs {
					t.Errorf("%d diagnostics ran, want %d", got, runs)
				}
				if took := time.Since(start); took != want {
					t.Errorf("it took %v, want %v", took, want)
				}
			})
		})
	}
}

// The archive holds what was read from a node before it stopped answering, also when that is only its
// Status, and bundle.json says what is missing and that the node stopped. The status then says that it
// lacks the node's Info, and chalkctl status still fails.
func TestDebugBundleOfANodeThatStops(t *testing.T) {
	for at, missing := range map[string][]string{
		nodev1connect.NodeServiceInfoProcedure: {"status.json", "status.txt"},
		nodev1connect.NodeServiceLogsProcedure: {"journal/demo.service.log"},
	} {
		t.Run(path.Base(at), func(t *testing.T) {
			ta := newTestApp(t)
			addr, _ := bundledNodeAt(t, ta, &fakeDiagnose{})
			bundled := ta.wrap
			var stopped atomic.Bool
			ta.setWrap(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == at {
						stopped.Store(true)
					}
					if stopped.Load() {
						panic(http.ErrAbortHandler)
					}
					bundled(next).ServeHTTP(w, r)
				})
			})
			out := filepath.Join(ta.dir, "n1.tar.gz")
			if err := ta.run(context.Background(), ta.args([]string{"debug-bundle", "n1", "--out", out}, addr)); err != nil {
				t.Fatal(err)
			}
			files := readArchive(t, out)
			if got, want := slices.Sorted(maps.Keys(files)), []string{"bundle.json", "n1/status.json", "n1/status.txt"}; !slices.Equal(got, want) {
				t.Errorf("the archive holds %q, want %q", got, want)
			}
			for _, name := range []string{"n1/status.txt", "n1/status.json"} {
				if !strings.Contains(files[name], "demo.service") {
					t.Errorf("%s lacks the failed unit:\n%s", name, files[name])
				}
			}
			var index bundleIndex
			if err := json.Unmarshal([]byte(files["bundle.json"]), &index); err != nil {
				t.Fatal(err)
			}
			if got := slices.Sorted(maps.Keys(index.Nodes["n1"].Missing)); !slices.Equal(got, missing) {
				t.Errorf("bundle.json names %q as missing, want %q", got, missing)
			}
			if at == nodev1connect.NodeServiceInfoProcedure {
				if got := index.Nodes["n1"].Missing["status.json"]; !strings.HasPrefix(got, "info unknown: ") {
					t.Errorf("bundle.json says of status.json: %q", got)
				}
				if got := files["n1/status.txt"]; !strings.Contains(got, "info unknown") {
					t.Errorf("status.txt does not say that Info is missing:\n%s", got)
				}
				var status statusJSON
				if err := json.Unmarshal([]byte(files["n1/status.json"]), &status); err != nil {
					t.Fatal(err)
				}
				if status.Healthy || !slices.Contains(status.Problems, "info unknown") || status.Info != nil {
					t.Errorf("status.json: healthy %v, problems %q, info %s", status.Healthy, status.Problems, status.Info)
				}
			}
			if got := index.Nodes["n1"].Error; !strings.HasPrefix(got, "stopped answering: ") {
				t.Errorf("bundle.json says of n1: %q", got)
			}
		})
	}
}

// Although readStatus returns what Status has when Info fails, chalkctl status does not print it as a
// complete status.
func TestStatusWithoutInfo(t *testing.T) {
	ta := newTestApp(t)
	addr, _ := bundledNodeAt(t, ta, &fakeDiagnose{})
	bundled := ta.wrap
	ta.setWrap(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == nodev1connect.NodeServiceInfoProcedure {
				panic(http.ErrAbortHandler)
			}
			bundled(next).ServeHTTP(w, r)
		})
	})
	for _, output := range []string{"text", "json"} {
		ta.stdout.Reset()
		if err := ta.run(context.Background(), ta.args([]string{"status", "n1", "-o", output}, addr)); err == nil || ta.stdout.Len() > 0 {
			t.Errorf("status n1 -o %s: %v, it prints:\n%s", output, err, ta.stdout)
		}
	}
	ta.stdout.Reset()
	if err := ta.run(context.Background(), ta.args([]string{"status"}, "n1="+addr)); err != nil || !strings.Contains(ta.stdout.String(), "unreachable") {
		t.Errorf("status: %v\n%s", err, ta.stdout)
	}
}

// The role that a diagnostic has in the node's image decides whether the archive holds it.
func TestBundleRunsOf(t *testing.T) {
	required := []*nodev1.DiagnosticParameter{{Name: "address"}}
	for _, c := range []struct {
		d    *nodev1.Diagnostic
		runs int
	}{
		{&nodev1.Diagnostic{Name: "addresses", Role: "reader"}, 1},
		{&nodev1.Diagnostic{Name: "routes", Role: "reader"}, 2},
		{&nodev1.Diagnostic{Name: "routes", Role: "operator"}, 0},
		{&nodev1.Diagnostic{Name: "route-get", Role: "reader", Parameters: required}, 0},
		{&nodev1.Diagnostic{Name: "leases", Role: "operator"}, 0},
		{&nodev1.Diagnostic{Name: "nft-ruleset", Role: "operator"}, 1},
		{&nodev1.Diagnostic{Name: "nft-ruleset", Role: "admin"}, 0},
	} {
		if got := len(bundleRunsOf(c.d)); got != c.runs {
			t.Errorf("%s of the role %s: %d runs, want %d", c.d.Name, c.d.Role, got, c.runs)
		}
	}
}
