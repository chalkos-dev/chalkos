package chalkctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"filippo.io/age/plugin"

	"github.com/chalkos-dev/chalkos/pkg/agefile"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
)

// pluginProgram is the name under which the test binary runs as the age plugin "demo".
const pluginProgram = "age-plugin-demo"

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == pluginProgram {
		os.Exit(runPlugin())
	}
	os.Exit(m.Run())
}

// runPlugin runs the age plugin "demo", which asks for a PIN each time it decrypts. The data of its
// identities is a post-quantum age key.
func runPlugin() int {
	demo, err := plugin.New("demo")
	if err != nil {
		panic(err)
	}
	demo.HandleIdentity(func(key []byte) (age.Identity, error) {
		identity, err := age.ParseHybridIdentity(string(key))
		return pinIdentity{demo, identity}, err
	})
	return demo.Main()
}

type pinIdentity struct {
	demo *plugin.Plugin
	key  age.Identity
}

func (i pinIdentity) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	if _, err := i.demo.RequestValue("PIN:", true); err != nil {
		return nil, err
	}
	return i.key.Unwrap(stanzas)
}

// pluginSecrets writes the test cluster's secrets encrypted to a new key of the plugin "demo". It
// returns the flags that name the file and the key, and a function that encrypts changed secrets to
// the file, as another writer does. The PIN prompt fails once its context has ended, as on a
// terminal.
func pluginSecrets(t *testing.T, ta *testApp) (flavor.SecretsFlags, func(clustersecrets.Secrets)) {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	programs := t.TempDir()
	if err := os.Symlink(program, filepath.Join(programs, pluginProgram)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", programs+string(filepath.ListSeparator)+os.Getenv("PATH"))
	key, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	path, identity := filepath.Join(ta.dir, "secrets.age"), filepath.Join(ta.dir, "identity")
	writeFile(t, identity, plugin.EncodeIdentity("demo", []byte(key.String()))+"\n")
	encrypt := func(s clustersecrets.Secrets) {
		t.Helper()
		s.Recipients = []string{key.Recipient().String()}
		data, err := s.Encrypt(key.Recipient())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, string(data))
	}
	encrypt(ta.secrets)
	ta.app.identityParses = &identityCache{parsed: map[string]func() ([]age.Identity, error){}}
	ta.readSecret = func(ctx context.Context, _ string) ([]byte, error) {
		if ctx.Err() != nil {
			return nil, cli.ErrInterrupted
		}
		return []byte("1234"), nil
	}
	return flavor.SecretsFlags{Path: path, Identities: []string{identity}}, encrypt
}

func recordPending(s *clustersecrets.Secrets) error {
	s.RecordPending([]clustersecrets.PendingRevocation{{Name: "w1"}}, time.Now())
	return nil
}

// A record that must be written after the command's context ended may need the file decrypted again,
// because another writer changed it. The age plugin then still asks for its PIN.
func TestRecordAfterItsContextEndedDecryptsAgain(t *testing.T) {
	ta := newTestApp(t)
	flags, encrypt := pluginSecrets(t, ta)
	ctx, cancel := context.WithCancel(t.Context())
	file, err := ta.openSecretsPerWrite(ctx, flags, changeFlags{})
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	changed, err := ta.updateSecretsFile(ctx, file, func(s *clustersecrets.Secrets) error {
		_, err := s.Revoke("w1", "", time.Now())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	encrypt(changed)
	cancel()
	got, err := ta.updateSecretsFile(context.WithoutCancel(ctx), file, recordPending)
	if err != nil {
		t.Fatalf("the record after the context ended: %v", err)
	}
	if len(got.PendingRevocations) != 1 {
		t.Errorf("the file records %v", got.PendingRevocations)
	}
	if ta.app.identityParses.parses != 1 {
		t.Errorf("%d identity parses, want one", ta.app.identityParses.parses)
	}
}

// updateSecrets opens the file again, so a record written after the command's context ended is
// decrypted with the identities that an earlier update parsed.
func TestRecordAfterItsContextEndedOpensTheFileAgain(t *testing.T) {
	ta := newTestApp(t)
	flags, _ := pluginSecrets(t, ta)
	ctx, cancel := context.WithCancel(t.Context())
	if _, err := ta.updateSecrets(ctx, flags, func(*clustersecrets.Secrets) error { return errUnchanged }); err != nil {
		t.Fatal(err)
	}
	cancel()
	got, err := ta.updateSecrets(context.WithoutCancel(ctx), flags, recordPending)
	if err != nil {
		t.Fatalf("the record after the context ended: %v", err)
	}
	if len(got.PendingRevocations) != 1 {
		t.Errorf("the file records %v", got.PendingRevocations)
	}
}

// Two users of the cached identities keep their own contexts, in whatever order they ask for the
// identities and decrypt.
func TestCachedIdentitiesKeepEachContext(t *testing.T) {
	ta := newTestApp(t)
	flags, _ := pluginSecrets(t, ta)
	data, err := os.ReadFile(flags.Path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	command, err := ta.identities(ctx, flags)()
	if err != nil {
		t.Fatal(err)
	}
	record, err := ta.identities(context.WithoutCancel(ctx), flags)()
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	decrypt := func(ids []age.Identity) error {
		_, err := agefile.Decrypt(data, func() ([]age.Identity, error) { return ids, nil })
		return err
	}
	for range 2 {
		if err := decrypt(command); err == nil {
			t.Error("the ended command still decrypts")
		}
		if err := decrypt(record); err != nil {
			t.Errorf("the record does not decrypt: %v", err)
		}
	}
}

// age tries its native identities before those of a plugin. The cache must keep it that way, so that
// a plugin does not ask for its PIN, or fail without its hardware key, if a native identity decrypts.
func TestCachedIdentitiesKeepNativeOnesFirst(t *testing.T) {
	ta := newTestApp(t)
	flags, _ := pluginSecrets(t, ta)
	pluginLine, err := os.ReadFile(flags.Identities[0])
	if err != nil {
		t.Fatal(err)
	}
	_, native, err := plugin.ParseIdentity(strings.TrimSpace(string(pluginLine)))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, flags.Identities[0], string(pluginLine)+string(native)+"\n")
	ta.readSecret = func(context.Context, string) ([]byte, error) {
		t.Error("the plugin asked for its PIN")
		return []byte("1234"), nil
	}
	data, err := os.ReadFile(flags.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agefile.Decrypt(data, ta.identities(t.Context(), flags)); err != nil {
		t.Fatal(err)
	}
}
