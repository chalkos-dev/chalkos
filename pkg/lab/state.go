package lab

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// ChalkdPort is the port chalkd serves on in the guest.
const ChalkdPort = 50000

// Lab is a lab cluster as its state directory records it: a VM for each of its nodes, connected
// by a switch, with ports on 127.0.0.1 that reach chalkd and the API servers.
type Lab struct {
	// Dir is the lab's state directory. ReadLab sets it; lab.json does not record it.
	Dir string `json:"-"`
	// Name is the lab file's metadata.name, which names the lab's state directory.
	Name string `json:"name"`
	// FirmwareCode is the OVMF code every VM runs, and FirmwareVars the variable store with the
	// lab's Secure Boot keys enrolled, which each VM starts from.
	FirmwareCode  string         `json:"firmwareCode"`
	FirmwareVars  string         `json:"firmwareVars"`
	Nodes         []Node         `json:"nodes"`
	GuestForwards []GuestForward `json:"guestForwards,omitempty"`
}

// Node is the VM of a node of a lab.
type Node struct {
	Name string `json:"name"`
	// Image is the image the node's first disk was made from: its directory, absolute, or its
	// reference in a registry by digest, repository@sha256:….
	Image string `json:"image"`
	// MAC is the address of the VM's NIC on the lab network.
	MAC      string `json:"mac"`
	MemoryMB int    `json:"memoryMB"`
	CPUs     int    `json:"cpus"`
	// Disks are the VM's disks: the first is backed by the node's image, the others start empty.
	Disks []Disk `json:"disks"`
	// ChalkdPort is the port on 127.0.0.1 that reaches the node's chalkd.
	ChalkdPort int `json:"chalkdPort"`
	// Forwards are the further ports of the node the host reaches on 127.0.0.1, as the lab file
	// names them.
	Forwards []Forward `json:"forwards,omitempty"`
}

// Disk is a disk of a lab's VM: its size, as qemu-img takes it, and the serial number the VM
// sees, empty for none.
type Disk struct {
	Size   string `json:"size"`
	Serial string `json:"serial,omitempty"`
}

// DiskPath is the file of disk i of a node's VM in the lab's state directory.
func (l *Lab) DiskPath(n Node, i int) string {
	if i == 0 {
		return filepath.Join(l.Dir, n.Name, "disk.qcow2")
	}
	return filepath.Join(l.Dir, n.Name, fmt.Sprintf("disk%d.qcow2", i))
}

const labFile = "lab.json"

// StateRoot is where chalklab keeps its labs: $XDG_STATE_HOME/chalklab, or
// ~/.local/state/chalklab.
func StateRoot() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("find the state directory: %w", err)
		}
		base = filepath.Join(home, ".local", "state")
	}
	if !filepath.IsAbs(base) {
		return "", fmt.Errorf("XDG_STATE_HOME is %q, not an absolute path", base)
	}
	return filepath.Join(base, "chalklab"), nil
}

// namePattern is the pattern of a lab file's metadata.name, which keeps a lab's name to one
// element of a path.
var namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// StateDir is the state directory of the lab of that name, which is no symbolic link.
func StateDir(name string) (string, error) {
	if !namePattern.MatchString(name) {
		return "", fmt.Errorf("%q is not a lab's name: lower-case letters, digits, '-' and '.', starting and ending with a letter or digit", name)
	}
	root, err := StateRoot()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, name)
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a symbolic link, not a lab's state directory", dir)
	}
	return dir, nil
}

// ReadLab reads the lab of a state directory.
func ReadLab(dir string) (*Lab, error) {
	data, err := os.ReadFile(filepath.Join(dir, labFile))
	if err != nil {
		return nil, err
	}
	l := &Lab{Dir: dir}
	if err := json.Unmarshal(data, l); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Join(dir, labFile), err)
	}
	return l, nil
}

// destroyedPrefix starts the name a lab's state directory is renamed to in the state root when
// it is removed.
const destroyedPrefix = ".destroyed-"

// Remove removes a lab's state directory. It renames it out of the lab's name first, so a removal
// that fails leaves nothing under the name, and RemoveDestroyed, not a lab created under the name
// since, gets the rest.
func Remove(dir string) error {
	tomb := filepath.Join(filepath.Dir(dir), destroyedPrefix+filepath.Base(dir)+"-"+rand.Text())
	if err := renameNoReplace(dir, tomb); err != nil {
		return err
	}
	if err := os.RemoveAll(tomb); err != nil {
		return fmt.Errorf("the lab is gone from its name, and the next create or destroy removes the rest: %w", err)
	}
	return nil
}

// renameNoReplace renames oldpath to newpath, which must not exist. On a file system without
// RENAME_NOREPLACE it checks newpath and renames plainly.
func renameNoReplace(oldpath, newpath string) error {
	err := unix.Renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, unix.RENAME_NOREPLACE)
	if noReplaceUnsupported(err) {
		if _, err := os.Lstat(newpath); !errors.Is(err, os.ErrNotExist) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrExist}
		}
		return os.Rename(oldpath, newpath)
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

// noReplaceUnsupported reports whether renameat2 failed because the file system or kernel has no
// RENAME_NOREPLACE.
func noReplaceUnsupported(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS)
}

// RemoveDestroyed removes what removals of labs that failed left in the state root.
func RemoveDestroyed() error {
	root, err := StateRoot()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), destroyedPrefix) {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Write records the lab in its state directory.
func (l *Lab) Write() error {
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(l.Dir, labFile), append(data, '\n'), 0o600)
}

// Node returns the lab's node of the name.
func (l *Lab) Node(name string) (Node, error) {
	for _, n := range l.Nodes {
		if n.Name == name {
			return n, nil
		}
	}
	return Node{}, fmt.Errorf("the lab %s has no node %s; its nodes are %v", l.Name, name, l.NodeNames())
}

// VMConfig is the VM of a node of the lab: its disks, firmware variables, TPM state and console
// log are in the node's directory of the state directory, and the switch's sockets in switch.
func (l *Lab) VMConfig(n Node) VMConfig {
	forwards := append([]Forward{{Host: n.ChalkdPort, Guest: ChalkdPort}}, n.Forwards...)
	return VMConfig{
		Name:          n.Name,
		Dir:           filepath.Join(l.Dir, n.Name),
		FirmwareCode:  l.FirmwareCode,
		FirmwareVars:  l.FirmwareVars,
		Disks:         l.vmDisks(n),
		MemoryMB:      n.MemoryMB,
		CPUs:          n.CPUs,
		TPM:           true,
		Forwards:      forwards,
		GuestForwards: l.GuestForwards,
		Switch:        filepath.Join(l.Dir, "switch"),
		MAC:           n.MAC,
		GuestAgent:    true,
	}
}

// vmDisks are the disks of a node's VM.
func (l *Lab) vmDisks(n Node) []VMDisk {
	var disks []VMDisk
	for i, d := range n.Disks {
		disks = append(disks, VMDisk{Path: l.DiskPath(n, i), Serial: d.Serial})
	}
	return disks
}

// Running reports whether the VM of the configuration runs.
func Running(c VMConfig) bool {
	_, ok := runningPID(c.pidPath(), c.Dir)
	return ok
}

// socketPaths are the Unix sockets of a lab, which must fit the 107 bytes a socket path holds.
func (l *Lab) socketPaths() []string {
	// A VM's side of the switch is a socket named after its PID and a counter.
	paths := []string{filepath.Join(l.Dir, "switch", "ctl"), filepath.Join(l.Dir, "switch", ".0000000-00000")}
	for _, n := range l.Nodes {
		c := l.VMConfig(n)
		paths = append(paths, c.qmpPath(), c.GuestAgentSocket(), filepath.Join(c.tpmDir(), "swtpm.sock"))
	}
	return paths
}

// CheckSockets fails when a socket of the lab would not fit a Unix socket's path.
func (l *Lab) CheckSockets() error {
	for _, p := range l.socketPaths() {
		if len(p) > 107 {
			return errors.New("the lab's sockets, such as " + p + ", would be longer than a Unix socket's path may be; set XDG_STATE_HOME to a shorter directory")
		}
	}
	return nil
}

// NodeNames are the names of the lab's nodes, in its order.
func (l *Lab) NodeNames() []string {
	var names []string
	for _, n := range l.Nodes {
		names = append(names, n.Name)
	}
	return names
}

// Stopped are the names of the lab's nodes whose VMs do not run.
func (l *Lab) Stopped() []string {
	var stopped []string
	for _, n := range l.Nodes {
		if !Running(l.VMConfig(n)) {
			stopped = append(stopped, n.Name)
		}
	}
	return stopped
}
