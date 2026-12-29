// Package engine runs throwaway containers through the podman or docker command
// line.
//
// Isolation, per run:
//   - one --internal bridge network: containers have no default route
//   - no engine DNS on podman (it can forward queries to the host's resolvers);
//     service names are written to /etc/hosts instead
//   - no IPv6 inside containers: the bridge's link-local address stays, and under
//     a rootful engine that address is the host
//   - no published ports, no engine socket, no-new-privileges, a short
//     capability list, and pids and memory limits
//
// Everything created is labelled undisaster=1, undisaster.scope=<scope> and
// undisaster.run=<runID>. Nothing without those labels is ever removed.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

const (
	// Limits for each container. They stop a broken app from taking the host
	// down; they are generous enough for a database or a PHP or Java app.
	pidsLimit   = 1024
	shmSize     = "1g" // counts against the memory limit
	memoryLimit = "2g" // swap is set to the same total, so none is added

	labelBase = "undisaster"

	// helperImage makes HTTP probes and, for docker, deletes files the user
	// does not own. Pinned so that a drill does not change under the user.
	helperImage = "docker.io/curlimages/curl:8.17.0"
)

// capabilities is what official images need when they start as root, chown their
// data folder and switch user. Left out of the engine defaults: NET_RAW (forged
// packets), MKNOD, AUDIT_WRITE, SETFCAP, SETPCAP, SYS_CHROOT.
var capabilities = []string{
	"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL",
	"NET_BIND_SERVICE", "SETGID", "SETUID",
}

// HelperImages lists images the engine itself needs. Pull them before a drill:
// HTTP and RemoveTree never pull.
func HelperImages() []string { return []string{helperImage} }

type cli struct {
	bin      string // podman | docker
	rootless bool   // rootless podman
	// mayGainPrivileges leaves out no-new-privileges for podman run by root with AppArmor.
	// Together they stop programs in the container from sending signals to themselves, and
	// those written in Go then hang, such as the one that starts PostgreSQL. AppArmor and
	// the short list of capabilities remain.
	mayGainPrivileges bool
	label             string // labelBase, except in tests, which must not see real runs
	scope             string // Cleanup never goes beyond it
	storage           string // where the engine keeps containers, "" when unknown

	mu      sync.Mutex        // guards network and container creation
	helpers map[string]string // run ID -> probe container
	locks   sync.Map          // run ID -> *sync.Mutex; mu guards only helpers
	nets    sync.Map          // run IDs whose network has been made and checked
}

var _ model.Engine = (*cli)(nil)

// New returns the named engine: podman, docker, or "" for the first that works,
// podman first. It fails when the engine is installed but not usable. Engines with
// different scopes, such as one per work folder, never clean up each other's runs.
func New(name, scope string) (model.Engine, error) {
	if !runIDRe.MatchString(scope) {
		return nil, fmt.Errorf("bad engine scope %q", scope)
	}
	switch name {
	case "podman", "docker":
		return open(name, scope)
	case "":
		p, perr := open("podman", scope)
		if perr == nil {
			return p, nil
		}
		d, derr := open("docker", scope)
		if derr == nil {
			return d, nil
		}
		return nil, fmt.Errorf("no container engine works here: %w; %w", perr, derr)
	}
	return nil, fmt.Errorf("unknown engine %q: use podman or docker", name)
}

// ErrNotInstalled means there is no such program, rather than one that does not work.
var ErrNotInstalled = errors.New("is not installed")

func open(bin, scope string) (*cli, error) {
	if _, err := exec.LookPath(bin); err != nil {
		return nil, fmt.Errorf("%s %w", bin, ErrNotInstalled)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // a busy machine can be slow
	defer cancel()
	c := &cli{bin: bin, label: labelBase, scope: scope, helpers: map[string]string{}}
	if bin == "podman" {
		out, err := c.run(ctx, nil, nil, "info", "--format", "{{.Host.Security.Rootless}} {{.Host.ServiceIsRemote}} {{.Host.Security.AppArmorEnabled}} {{.Store.GraphRoot}}")
		if err != nil {
			return nil, err
		}
		f := strings.SplitN(strings.TrimSpace(out), " ", 4)
		if len(f) != 4 {
			return nil, fmt.Errorf("podman info: unexpected output %q", tail(out, 100))
		}
		if f[1] == "true" {
			return nil, errors.New("podman is a remote client here: undisaster needs podman on the same machine")
		}
		c.rootless, c.storage = f[0] == "true", f[3]
		c.mayGainPrivileges = !c.rootless && f[2] == "true"
		return c, nil
	}
	out, err := c.run(ctx, nil, nil, "--version")
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.ToLower(out), "podman") {
		return nil, errors.New("the docker command here is podman: set engine: podman")
	}
	// Also proves that the daemon answers.
	out, err = c.run(ctx, nil, nil, "info", "--format", "{{.DockerRootDir}}")
	c.storage = strings.TrimSpace(out)
	return c, err
}

func (c *cli) Name() string { return c.bin }

// Storage is where images, volumes and what containers write are kept.
func (c *cli) Storage() string { return c.storage }

var (
	runIDRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
	serviceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
	ctrRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	imageRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@-]*$`)
	envRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
)

func (c *cli) netName(runID string) string      { return "undisaster-" + runID }
func (c *cli) ctrName(runID, svc string) string { return "undisaster-" + runID + "-" + svc }
func (c *cli) helperName(runID string) string   { return "undisaster-" + runID + ".probe" }
func (c *cli) labels(runID string) []string {
	return []string{"--label=" + c.label + "=1", "--label=" + c.label + ".scope=" + c.scope, "--label=" + c.label + ".run=" + runID}
}

func (c *cli) owned(l map[string]string) bool {
	return l[c.label] == "1" && l[c.label+".scope"] == c.scope && l[c.label+".run"] != ""
}

// Start implements model.Engine. When the container was created but did not
// start, its ID is returned with the error so that its logs can be read.
func (c *cli) Start(ctx context.Context, runID string, svc model.Service, binds map[string]string) (string, error) {
	if !runIDRe.MatchString(runID) {
		return "", fmt.Errorf("bad run ID %q", runID)
	}
	if !serviceRe.MatchString(svc.Name) || strings.EqualFold(svc.Name, "localhost") {
		return "", fmt.Errorf("bad service name %q: use letters, digits, - and _", svc.Name)
	}
	mounts, err := bindArgs(binds, c.bin == "podman")
	if err != nil {
		return "", fmt.Errorf("service %s: %w", svc.Name, err)
	}
	envFile, envNames, envExtra, err := splitEnv(svc.Env, os.Environ())
	if err != nil {
		return "", fmt.Errorf("service %s: %w", svc.Name, err)
	}

	defer c.lockRun(runID)()
	if err := c.ensureNetwork(ctx, runID); err != nil {
		return "", err
	}
	ref, err := c.localImage(ctx, svc.Image)
	if err != nil {
		return "", fmt.Errorf("service %s: %w", svc.Name, err)
	}
	vols, err := c.imageVolumes(ctx, runID, svc.Name, ref, binds)
	if err != nil {
		return "", fmt.Errorf("service %s: %w", svc.Name, err)
	}

	args := c.createArgs(runID, c.ctrName(runID, svc.Name), svc.Name)
	for _, k := range capabilities {
		args = append(args, "--cap-add="+k)
	}
	args = append(args, "--label="+c.label+".service="+svc.Name)
	if end, ok := ctx.Deadline(); ok && c.bin == "podman" {
		// Should undisaster be killed, a restored app must not run on for ever.
		args = append(args, "--timeout="+strconv.Itoa(int((time.Until(end)+5*time.Minute).Seconds())))
	}
	args = append(args, mounts...)
	args = append(args, vols...)
	if svc.User != "" {
		args = append(args, "--user="+svc.User)
	}
	if svc.Memory != "" { // after the general limit, so it wins
		args = append(args, "--memory="+svc.Memory, "--memory-swap="+svc.Memory)
	}
	// The env-file is a pipe on stdin: unlike a file on disk, it cannot be left
	// behind by a crash.
	args = append(args, "--env-file=/dev/stdin")
	for _, n := range envNames {
		args = append(args, "--env="+n)
	}
	args = append(append(args, ref), svc.Command...)
	id, err := c.launch(ctx, runID, args, envExtra, envFile)
	if err != nil {
		return id, fmt.Errorf("start service %s: %w", svc.Name, err)
	}
	return id, nil
}

// createArgs holds the settings every container on a run's network gets.
func (c *cli) createArgs(runID, name, host string) []string {
	a := []string{"create", "--pull=never", "--name=" + name, "--hostname=" + host}
	a = append(a, c.labels(runID)...)
	a = append(a,
		"--network="+c.netName(runID),
		// Nothing listens there, so outside names fail at once. On docker this
		// also stops the built-in DNS from forwarding through the host.
		"--dns=127.0.0.1",
		// One SELinux level for the whole run: ":Z" then keeps other containers
		// out while two services can still share a folder. No effect elsewhere.
		"--security-opt=label=level:"+selinuxLevel(runID),
		"--cap-drop=ALL",
		"--pids-limit="+strconv.Itoa(pidsLimit),
		"--shm-size="+shmSize, // PostgreSQL builds large indexes in it; the engines' own 64 MB can be too little
		"--memory="+memoryLimit,
		"--memory-swap="+memoryLimit,
		"--no-healthcheck",
		"--log-opt=max-size=10m",
	)
	if !c.mayGainPrivileges {
		a = append(a, "--security-opt=no-new-privileges")
	}
	a = append(a, ipv6Off()...)
	if c.bin == "podman" {
		// Podman's default log driver can be the system journal, where a restored
		// app's output would outlive the drill. It also copies the host's proxy
		// settings into containers.
		return append(a, "--log-driver=k8s-file", "--http-proxy=false")
	}
	return append(a, "--log-driver=json-file", "--network-alias="+host)
}

// ipv6Off leaves containers without any IPv6 address. Listening on [::] still
// works and takes IPv4 connections; binding ::1 does not.
func ipv6Off() []string {
	// A Linux host booted without IPv6 has no such setting, and setting it fails.
	if _, err := os.Stat("/proc/sys/net"); err == nil {
		if _, err := os.Stat("/proc/sys/net/ipv6"); err != nil {
			return nil
		}
	}
	return []string{"--sysctl=net.ipv6.conf.all.disable_ipv6=1", "--sysctl=net.ipv6.conf.default.disable_ipv6=1"}
}

func selinuxLevel(runID string) string {
	h := fnv.New32a()
	h.Write([]byte(runID))
	n := h.Sum32()
	lo, hi := n%512, 512+(n>>16)%512
	return fmt.Sprintf("s0:c%d,c%d", lo, hi)
}

// bindArgs turns host path -> container path into arguments, parents first.
func bindArgs(binds map[string]string, podman bool) ([]string, error) {
	hosts := make([]string, 0, len(binds))
	for h := range binds {
		hosts = append(hosts, h)
	}
	sort.Slice(hosts, func(i, j int) bool {
		a, b := binds[hosts[i]], binds[hosts[j]]
		if a != b {
			return a < b
		}
		return hosts[i] < hosts[j]
	})
	var args []string
	for _, h := range hosts {
		to := binds[h]
		if !filepath.IsAbs(h) || !path.IsAbs(to) || path.Clean(to) == "/" {
			return nil, fmt.Errorf("mount %q to %q: both must be absolute paths", h, to)
		}
		if strings.ContainsAny(h+to, "\n\r\x00") || strings.Contains(to, ":") || strings.Contains(h, ":") && strings.ContainsAny(h+to, `,"`) {
			return nil, fmt.Errorf("mount %q to %q: the engine cannot mount such a path", h, to)
		}
		// Docker would create a missing folder, as root.
		fi, err := os.Lstat(h)
		if err != nil {
			return nil, fmt.Errorf("mount: %w", err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("mount %q: refusing a symlink", h)
		}
		if _, err := os.Lstat(filepath.Join(h, MarkerFile)); err == nil {
			return nil, fmt.Errorf("mount %q: refusing the run folder itself, mount something below it", h)
		}
		if strings.Contains(h, ":") {
			bind := "--mount=type=bind,source=" + h + ",target=" + to
			if podman {
				bind += ",relabel=private" // docker has no such option
			}
			args = append(args, bind)
			continue
		}
		args = append(args, "--volume="+h+":"+to+":Z")
	}
	return args, nil
}

// clientEnv matches names that would change how podman or docker itself behaves.
var clientEnv = regexp.MustCompile(`^(_?CONTAINER.*|PODMAN_.*|DOCKER_.*|BUILDAH_.*|STORAGE_.*|REGISTRY_.*|REGISTRIES_.*|NETAVARK_.*|XDG_.*|DBUS_.*|LD_.*|GO[A-Z]+|SSL_CERT_.*|LISTEN_.*|NOTIFY_SOCKET|TMPDIR|PATH|HOME|(?i:.*_proxy))$`)

// splitEnv returns env-file content, plus names and settings for values an
// env-file cannot carry, which go through the engine client's own environment.
func splitEnv(env map[string]string, parent []string) (file []byte, names, extra []string, err error) {
	inherited := map[string]bool{}
	for _, kv := range parent {
		k, _, _ := strings.Cut(kv, "=")
		inherited[k] = true
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := env[k]
		if !envRe.MatchString(k) {
			return nil, nil, nil, fmt.Errorf("bad environment name %q", k)
		}
		if strings.ContainsRune(v, 0) {
			return nil, nil, nil, fmt.Errorf("environment %s: a value cannot contain a NUL byte", k)
		}
		// Both engines read env-files line by line with a 64 KiB limit.
		if !strings.ContainsAny(v, "\r\n") && len(v) < 32<<10 {
			file = append(file, k+"="+v+"\n"...)
			continue
		}
		if inherited[k] || clientEnv.MatchString(k) {
			return nil, nil, nil, fmt.Errorf("environment %s: a value with line breaks is not possible under this name", k)
		}
		names = append(names, k)
		extra = append(extra, k+"="+v)
	}
	return file, names, extra, nil
}

// imageVolumes gives each VOLUME of the image a labelled volume. Left alone, the
// engine would create anonymous ones that Cleanup could not recognise.
func (c *cli) imageVolumes(ctx context.Context, runID, svc, ref string, binds map[string]string) ([]string, error) {
	out, err := c.run(ctx, nil, nil, "image", "inspect", "--format={{json .Config.Volumes}}", ref)
	if err != nil {
		return nil, err
	}
	var vols map[string]struct{}
	if err := json.Unmarshal([]byte(out), &vols); err != nil {
		return nil, fmt.Errorf("read image volumes: %w", err)
	}
	bound := map[string]bool{}
	for _, to := range binds {
		bound[path.Clean(to)] = true
	}
	var paths []string
	for v := range vols {
		p := path.Clean(v)
		if path.IsAbs(p) && p != "/" && !bound[p] && !strings.Contains(p, ":") {
			paths = append(paths, p)
			bound[p] = true
		}
	}
	sort.Strings(paths)
	var args []string
	for i, p := range paths {
		name := fmt.Sprintf("%s-%d", c.ctrName(runID, svc), i)
		create := append(append([]string{"volume", "create"}, c.labels(runID)...), name)
		if _, err := c.run(ctx, nil, nil, create...); err != nil {
			return nil, err
		}
		args = append(args, "--volume="+name+":"+p)
	}
	return args, nil
}

// launch creates and starts a container on the run's network. Podman containers
// learn each other's addresses before their first process runs.
func (c *cli) launch(ctx context.Context, runID string, args, extraEnv []string, stdin []byte) (string, error) {
	if stdin == nil {
		stdin = []byte{}
	}
	out, err := c.run(ctx, extraEnv, stdin, args...)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(out)
	if !ctrRe.MatchString(id) {
		return "", fmt.Errorf("%s create: unexpected output %q", c.bin, tail(out, 100))
	}
	if c.bin == "podman" {
		if _, err := c.run(ctx, nil, nil, "init", id); err != nil {
			return id, err
		}
		if err := c.writeHosts(ctx, runID, id); err != nil {
			return id, err
		}
	}
	_, err = c.run(ctx, nil, nil, "start", id)
	return id, err
}

type object struct {
	ID        string
	Name      string
	HostsPath string
	Internal  bool
	Labels    map[string]string // networks and volumes
	Config    struct {
		Hostname string
		Labels   map[string]string // containers
	}
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress string }
	}
}

func (o object) labels() map[string]string {
	if o.Config.Labels != nil {
		return o.Config.Labels
	}
	return o.Labels
}

func (c *cli) inspect(ctx context.Context, kind, id string) (object, error) {
	out, err := c.run(ctx, nil, nil, kind, "inspect", id)
	if err != nil {
		return object{}, err
	}
	var v []object
	if err := json.Unmarshal([]byte(out), &v); err != nil || len(v) != 1 {
		return object{}, fmt.Errorf("%s %s inspect %s: unexpected output", c.bin, kind, id)
	}
	return v[0], nil
}

const hostsHead = "127.0.0.1\tlocalhost\n"

// writeHosts replaces the new container's hosts file, which podman fills with
// the host's own entries, and adds the new name to the run's other containers.
func (c *cli) writeHosts(ctx context.Context, runID, newID string) error {
	ids, err := c.list(ctx, "container", runID)
	if err != nil {
		return err
	}
	var self object
	others := []object{}
	for _, id := range ids {
		o, err := c.inspect(ctx, "container", id)
		if err != nil {
			return err
		}
		if o.ID == newID {
			self = o
		} else if c.owned(o.labels()) {
			others = append(others, o)
		}
	}
	entry := func(o object) string {
		if ip := o.NetworkSettings.Networks[c.netName(runID)].IPAddress; ip != "" {
			return ip + "\t" + o.Config.Hostname + "\n"
		}
		return ""
	}
	mine := entry(self)
	if mine == "" || self.HostsPath == "" {
		return errors.New("podman gave the container no address on the drill network")
	}
	text := hostsHead + mine
	for _, o := range others {
		text += entry(o)
	}
	// Written in place: the file is bind mounted, so its inode must stay.
	if err := os.WriteFile(self.HostsPath, []byte(text), 0o644); err != nil {
		return fmt.Errorf("write hosts file: %w", err)
	}
	for _, o := range others {
		if o.HostsPath == "" {
			continue
		}
		f, err := os.OpenFile(o.HostsPath, os.O_WRONLY|os.O_APPEND, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue // that container has stopped
		}
		if err != nil {
			return fmt.Errorf("write hosts file: %w", err)
		}
		_, werr := f.WriteString(mine)
		if err := errors.Join(werr, f.Close()); err != nil {
			return fmt.Errorf("write hosts file: %w", err)
		}
	}
	return nil
}

func (c *cli) networkArgs(runID string) []string {
	a := append([]string{"network", "create", "--internal"}, c.labels(runID)...)
	if c.bin == "podman" {
		// Without DNS, netavark also gives the bridge no IPv4 address, so there is
		// no gateway through which a rootful host could be reached.
		a = append(a, "--disable-dns")
	} else {
		// An internal docker bridge still holds a host address by default, and
		// anything listening on all of the host's addresses would answer on it.
		a = append(a, "--driver=bridge", "--opt=com.docker.network.bridge.inhibit_ipv4=true")
	}
	return append(a, c.netName(runID))
}

// lockRun lets one thing at a time happen to a run, while other runs go on.
func (c *cli) lockRun(runID string) (unlock func()) {
	l, _ := c.locks.LoadOrStore(runID, &sync.Mutex{})
	l.(*sync.Mutex).Lock()
	return l.(*sync.Mutex).Unlock
}

func (c *cli) ensureNetwork(ctx context.Context, runID string) error {
	if _, ok := c.nets.Load(runID); ok {
		return nil
	}
	name := c.netName(runID)
	ids, err := c.list(ctx, "network", runID)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		if _, err := c.run(ctx, nil, nil, c.networkArgs(runID)...); err != nil {
			return err
		}
	}
	n, err := c.inspect(ctx, "network", name)
	if err != nil {
		return err
	}
	if !n.Internal || !c.owned(n.labels()) {
		return fmt.Errorf("network %s is not an isolated drill network: refusing to use it", name)
	}
	c.nets.Store(runID, true)
	return nil
}

func (c *cli) Running(ctx context.Context, id string) (bool, error) {
	if !ctrRe.MatchString(id) {
		return false, fmt.Errorf("bad container ID %q", id)
	}
	out, err := c.run(ctx, nil, nil, "container", "inspect", "--format={{.State.Running}}", id)
	switch out = strings.TrimSpace(out); {
	case err != nil:
		return false, err
	case out != "true" && out != "false":
		return false, fmt.Errorf("the container engine did not say whether the container runs: %q", out)
	}
	return out == "true", nil
}

// OutOfMemory reports whether a stopped container was killed at its memory limit.
func (c *cli) OutOfMemory(ctx context.Context, id string) bool {
	if !ctrRe.MatchString(id) {
		return false
	}
	out, err := c.run(ctx, nil, nil, "container", "inspect", "--format={{.State.OOMKilled}}", id)
	return err == nil && strings.TrimSpace(out) == "true"
}

// Exec implements model.Engine. argv is visible in the host's process list, so
// secrets belong in stdin or the service's environment. When ctx ends the client
// is killed; the process inside the container lasts until Cleanup.
//
// The error works with model.ExitCode only when the command ran and failed by
// itself: not when the engine failed, nor when the whole container stopped.
func (c *cli) Exec(ctx context.Context, id string, argv []string, stdin []byte) (string, error) {
	out := &capped{max: maxStdout}
	err := c.ExecTo(ctx, id, argv, stdin, out)
	if err != nil && out.full != nil {
		err = c.failure(ctx, "exec", "", out.full)
	}
	return out.b.String(), err
}

// ExecTo implements model.Engine. It does not promise that all output arrives: a client
// that loses its connection may still end well. Where that matters, ask for an end mark.
func (c *cli) ExecTo(ctx context.Context, id string, argv []string, stdin []byte, stdout io.Writer) error {
	if !ctrRe.MatchString(id) {
		return fmt.Errorf("bad container ID %q", id)
	}
	if len(argv) == 0 {
		return errors.New("exec: no command")
	}
	errOut, err := c.runTo(ctx, nil, stdin, stdout, execArgs(id, argv, stdin != nil)...)
	if err == nil {
		return nil
	}
	failure := c.failure(ctx, "exec", errOut, err)
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) {
		return failure
	}
	// 126 and 127 mean that the command could not run, or says so itself. ExitCode does
	// not count them as an answer, but its callers can tell them apart.
	if code := exit.ExitCode(); code != 126 && code != 127 && c.engineFailed(code, errOut) {
		return failure
	}
	// Both engines can pass off "the container is not running" as an ordinary
	// exit status, and a command killed along with its container proves nothing.
	if up, rerr := c.Running(ctx, id); rerr != nil {
		return fmt.Errorf("%w (and the container could not be checked: %w)", failure, rerr)
	} else if !up {
		return fmt.Errorf("the container is not running: %w", failure)
	}
	return &commandError{failure, exit.ExitCode()}
}

// commandError is a command that ran inside a container and failed.
type commandError struct {
	error
	code int
}

func (e *commandError) ExitCode() int { return e.code }
func (e *commandError) Unwrap() error { return e.error }

// engineFailed recognises failures of the engine client itself. Podman uses 125 to
// 127, but also 255 with a last line of its own; docker uses 1 for its daemon's errors.
// A command that ends the same way is taken for an engine failure: calling a good
// backup bad would be worse.
func (c *cli) engineFailed(code int, stderr string) bool {
	if code < 0 || (code >= 125 && code <= 127) {
		return true
	}
	line := strings.TrimSpace(stderr)
	line = line[strings.LastIndexByte(line, '\n')+1:]
	if c.bin == "podman" {
		return code == 255 && strings.HasPrefix(line, "Error: ")
	}
	for _, p := range []string{"Error response from daemon", "Cannot connect to the Docker daemon", "error during connect", "permission denied while trying to connect"} {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

func execArgs(id string, argv []string, stdin bool) []string {
	a := []string{"exec"}
	if stdin {
		a = append(a, "--interactive")
	}
	return append(append(a, id), argv...)
}

func (c *cli) CopyIn(ctx context.Context, id, hostPath, containerPath string) error {
	if !ctrRe.MatchString(id) {
		return fmt.Errorf("bad container ID %q", id)
	}
	if !filepath.IsAbs(hostPath) || !path.IsAbs(containerPath) {
		return errors.New("copy: both paths must be absolute")
	}
	fi, err := os.Lstat(hostPath)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("copy %s: not a regular file", hostPath)
	}
	// Only a full disk stops the copy: on some systems the folder is out of reach.
	if c.storage != "" {
		if err := disk.Room(c.storage, fi.Size()); errors.Is(err, disk.ErrFull) {
			return fmt.Errorf("copy %s into the container: %w", filepath.Base(hostPath), err)
		}
	}
	_, err = c.run(ctx, nil, nil, "cp", hostPath, id+":"+containerPath)
	return err
}

// Logs returns the last lines of a container's output, or "" when there is none.
func (c *cli) Logs(ctx context.Context, id string, lines int) string {
	if !ctrRe.MatchString(id) || lines <= 0 {
		return ""
	}
	return c.combined(ctx, "logs", "--tail="+strconv.Itoa(lines), id)
}

// Pull fetches image unless it is already present.
func (c *cli) Pull(ctx context.Context, image string) error {
	if _, err := c.localImage(ctx, image); err == nil {
		return nil
	} else if !errors.Is(err, errNoImage) {
		return err
	}
	_, err := c.run(ctx, nil, nil, "pull", "--quiet", qualify(image))
	return err
}

var errNoImage = errors.New("image is not present")

// localImage returns the reference under which image is present locally.
func (c *cli) localImage(ctx context.Context, image string) (string, error) {
	// ":/" would select another transport, such as dir:/path.
	if !imageRe.MatchString(image) || strings.Contains(image, ":/") {
		return "", fmt.Errorf("bad image name %q", image)
	}
	refs := []string{qualify(image)}
	if c.bin == "podman" && refs[0] != image {
		refs = append(refs, "localhost/"+image) // built locally
	}
	for _, r := range refs {
		_, err := c.run(ctx, nil, nil, "image", "inspect", "--format={{.Id}}", r)
		if err == nil {
			return r, nil
		}
		if m := strings.ToLower(err.Error()); !strings.Contains(m, "no such image") && !strings.Contains(m, "not known") {
			return "", err
		}
	}
	return "", fmt.Errorf("%s: %w", image, errNoImage)
}

// qualify spells out Docker Hub, which podman does not assume.
func qualify(image string) string {
	first, _, slash := strings.Cut(image, "/")
	if !slash {
		return "docker.io/library/" + image
	}
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return image
	}
	return "docker.io/" + image
}
