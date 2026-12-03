package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const sandboxRootUID = 65534

type ociMount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options"`
}

func bind(src, dst string, readonly bool) ociMount {
	options := []string{"bind", "nosuid", "nodev", "private"}
	if readonly {
		options = append(options, "ro")
	}
	return ociMount{dst, "bind", src, options}
}

func (m *Manager) oci(rootfs, workspace, hostname string, args, environment []string, extra []ociMount, agent bool, cgroup string) map[string]any {
	mounts := []ociMount{
		{"/proc", "proc", "proc", []string{"nosuid", "noexec", "nodev"}},
		{"/dev", "tmpfs", "tmpfs", []string{"nosuid", "strictatime", "mode=755", "size=4m"}},
		{"/dev/pts", "devpts", "devpts", []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
		{"/dev/shm", "tmpfs", "shm", []string{"nosuid", "noexec", "nodev", "mode=1777", "size=32m"}},
		{"/tmp", "tmpfs", "tmpfs", []string{"nosuid", "nodev", "mode=1777", "size=64m"}},
		{"/run", "tmpfs", "tmpfs", []string{"nosuid", "nodev", "mode=755", "size=4m"}},
		bind(workspace, "/workspace", false),
	}
	mounts = append(mounts, extra...)
	caps := []string{"CAP_SETUID", "CAP_SETGID", "CAP_KILL"}
	if agent {
		caps = append(caps, "CAP_NET_ADMIN")
	}
	mapping := func(id int) []map[string]int {
		return []map[string]int{
			{"containerID": 0, "hostID": sandboxRootUID, "size": 1},
			{"containerID": execUID, "hostID": id, "size": 1},
		}
	}
	var namespaces []map[string]string
	for _, name := range []string{"pid", "ipc", "uts", "mount", "network", "user", "cgroup"} {
		namespaces = append(namespaces, map[string]string{"type": name})
	}
	denied := []string{"acct", "add_key", "bpf", "delete_module", "finit_module", "init_module", "io_uring_enter", "io_uring_register", "io_uring_setup", "kexec_file_load", "kexec_load", "keyctl", "open_by_handle_at", "perf_event_open", "pidfd_getfd", "process_vm_readv", "process_vm_writev", "ptrace", "reboot", "request_key", "setns", "swapoff", "swapon", "unshare", "userfaultfd", "mount", "umount2", "pivot_root", "move_mount", "open_tree", "fsopen", "fspick", "fsmount", "fsconfig", "mount_setattr"}
	filters := []map[string]any{
		{"names": denied, "action": "SCMP_ACT_ERRNO", "errnoRet": 1},
		{"names": []string{"clone3"}, "action": "SCMP_ACT_ERRNO", "errnoRet": 38},
	}
	for _, domain := range []int{17, 40} {
		filters = append(filters, map[string]any{"names": []string{"socket"}, "action": "SCMP_ACT_ERRNO", "errnoRet": 1, "args": []map[string]any{{"index": 0, "value": domain, "op": "SCMP_CMP_EQ"}}})
	}
	for _, flag := range []int{0x80, 0x20000, 0x2000000, 0x4000000, 0x8000000, 0x10000000, 0x20000000, 0x40000000} {
		filters = append(filters, map[string]any{"names": []string{"clone"}, "action": "SCMP_ACT_ERRNO", "errnoRet": 1, "args": []map[string]any{{"index": 0, "value": flag, "valueTwo": flag, "op": "SCMP_CMP_MASKED_EQ"}}})
	}
	linux := map[string]any{
		"namespaces": namespaces, "uidMappings": mapping(m.cfg.HostUID), "gidMappings": mapping(m.cfg.HostGID),
		"maskedPaths":   []string{"/proc/acpi", "/proc/kcore", "/proc/keys", "/proc/latency_stats", "/proc/sched_debug", "/proc/scsi", "/proc/timer_list"},
		"readonlyPaths": []string{"/proc/asound", "/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"},
		"seccomp":       map[string]any{"defaultAction": "SCMP_ACT_ALLOW", "syscalls": filters},
	}
	if cgroup != "" {
		linux["cgroupsPath"] = strings.TrimPrefix(cgroup, "/sys/fs/cgroup")
		linux["resources"] = map[string]any{
			"cpu":    map[string]any{"quota": 100000, "period": 100000},
			"memory": map[string]any{"limit": 805306368, "swap": 805306368},
			"pids":   map[string]any{"limit": 256},
		}
	}
	return map[string]any{
		"ociVersion": "1.1.0", "hostname": hostname,
		"root":   map[string]any{"path": rootfs, "readonly": true},
		"mounts": mounts, "linux": linux,
		"process": map[string]any{
			"terminal": false, "user": map[string]any{"uid": 0, "gid": 0}, "cwd": "/", "args": args, "env": environment,
			"noNewPrivileges": true, "capabilities": map[string]any{"bounding": caps, "effective": caps, "permitted": caps},
			"rlimits": []map[string]any{{"type": "RLIMIT_NOFILE", "hard": 4096, "soft": 4096}},
		},
	}
}

func writeOCI(dir string, spec map[string]any) error {
	data, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "config.json"), data, 0600)
}

func (m *Manager) startOCI(n *Node) error {
	run := filepath.Join(n.dir, "run")
	if err := os.Mkdir(run, 0700); err != nil {
		return err
	}
	if err := os.Chown(run, sandboxRootUID, sandboxRootUID); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(run, "guest"), nil, 0500); err != nil {
		return err
	}
	extra := []ociMount{bind(run, "/run/sbox", false), bind(m.cfg.Guest, "/run/sbox/guest", true)}
	if n.spec.SourceReadOnly {
		extra = append(extra, bind(filepath.Join(n.spec.Workspace, "src"), "/workspace/src", true))
	}
	if m.cfg.RuntimesDir != "" {
		extra = append(extra, bind(m.cfg.RuntimesDir, "/opt/runtimes", true))
	}
	env := []string{"LANG=C.UTF-8"}
	if n.network != nil {
		env = append(env, "SBOX_PROXY_PORT="+n.network.port())
	}
	spec := m.oci(m.cfg.RootFS, n.spec.Workspace, n.id, []string{"/run/sbox/guest", "--unix", "/run/sbox/guest.sock"}, env, extra, false, "")
	if n.network != nil {
		for _, ns := range spec["linux"].(map[string]any)["namespaces"].([]map[string]string) {
			if ns["type"] == "network" {
				ns["path"] = "/run/netns/" + n.network.peerNS
			}
		}
	}
	if err := writeOCI(n.dir, spec); err != nil {
		return err
	}
	cmd := trustedCommand(m.cfg.Crun, "--root", filepath.Join(n.dir, "oci"), "--cgroup-manager=disabled", "run", "--bundle", n.dir, n.id)
	cmd.Stdout, cmd.Stderr = &n.diagnostics, &n.diagnostics
	if _, err := n.start(cmd); err != nil {
		return err
	}
	n.transport = dialUnix(filepath.Join(run, "guest.sock"))
	return nil
}

func (m *Manager) AgentCommand(ctx context.Context, spec AgentSpec) (*exec.Cmd, error) {
	if !validID(spec.TaskID) || len(spec.Argv) == 0 || spec.Argv[0] == "" {
		return nil, errors.New("invalid agent launch request")
	}
	if err := m.prerequisites("agent"); err != nil {
		return nil, err
	}
	if err := m.prepareWorkspace(ctx, spec.TaskID, spec.Workspace); err != nil {
		return nil, err
	}
	for _, path := range []string{spec.ControlSocket, spec.ModelSocket} {
		if path != "" && !filepath.IsAbs(path) {
			return nil, errors.New("agent socket needs an absolute path")
		}
		if path != "" {
			if err := requireFile(path, os.ModeSocket); err != nil {
				return nil, err
			}
			if err := os.Chown(path, m.cfg.HostUID, m.cfg.HostGID); err != nil {
				return nil, err
			}
			if err := os.Chmod(path, 0600); err != nil {
				return nil, err
			}
		}
	}
	id := key(spec.TaskID, "agent")
	dir, err := m.createStateDir(id)
	if err != nil {
		return nil, err
	}
	if _, e := m.sessionDir(ctx, spec.Workspace); e != nil {
		return nil, errors.Join(e, os.RemoveAll(dir))
	}
	if err := m.writeAgentBundle(spec, dir, id); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	cmd := exec.CommandContext(ctx, m.cfg.Crun, "--root", filepath.Join(dir, "oci"), "--cgroup-manager=cgroupfs", "run", "--bundle", dir, id)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	return cmd, nil
}

func (m *Manager) writeAgentBundle(spec AgentSpec, dir, id string) error {
	instructionSource := filepath.Join(filepath.Dir(spec.Workspace), "instructions.md")
	info, err := os.Lstat(instructionSource)
	if err != nil {
		return fmt.Errorf("agent instructions: %w", err)
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || owner.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		return errors.New("agent instructions must be a host-owned regular file")
	}
	parent, err := os.Lstat(filepath.Dir(spec.Workspace))
	if err != nil {
		return err
	}
	owner, ok = parent.Sys().(*syscall.Stat_t)
	if !parent.IsDir() || !ok || owner.Uid != uint32(os.Geteuid()) || parent.Mode().Perm()&0077 != 0 {
		return errors.New("agent instruction source requires a private host directory")
	}
	extra := []ociMount{
		bind(m.cfg.Guest, "/run/sbox/guest", true), bind(m.cfg.SBX, "/bin/sbx", true),
		bind(filepath.Join(filepath.Dir(spec.Workspace), "agent-sessions"), "/workspace/.sbox/sessions", false),
		bind(instructionSource, "/workspace/AGENTS.md", true), bind(instructionSource, "/workspace/CLAUDE.md", true),
	}
	if model := filepath.Join(filepath.Dir(spec.Workspace), "models.json"); spec.Argv[0] == "pi" {
		if st, e := os.Lstat(model); e == nil {
			if !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || st.Mode().Perm()&022 != 0 {
				return errors.New("invalid model configuration")
			}
			extra = append(extra, ociMount{"/tmp/sbox-pi", "tmpfs", "tmpfs", []string{"nosuid", "nodev", "mode=0700", "uid=1000", "gid=1000", "size=16m"}}, bind(model, "/tmp/sbox-pi/models.json", true))
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
	}
	if spec.ControlSocket != "" {
		extra = append(extra, bind(spec.ControlSocket, "/run/sbox/control.sock", true))
	}
	if spec.ModelSocket != "" {
		extra = append(extra, bind(spec.ModelSocket, "/run/sbox/model.sock", true))
	}
	env := []string{"PATH=/opt/runtimes/bin:/usr/local/bin:/usr/bin:/bin", "HOME=/workspace", "LANG=C.UTF-8", "SBOX_CONTROL_SOCKET=/run/sbox/control.sock"}
	if spec.ModelSocket != "" {
		env = append(env, "SBOX_PROXY_URL=http://127.0.0.1:8174")
	}
	env = append(env, spec.Env...)
	args := append([]string{"/run/sbox/guest", "--agent"}, spec.Argv...)
	cgroup := filepath.Join(m.cfg.AgentCgroup, id)
	return writeOCI(dir, m.oci(m.cfg.AgentRootFS, spec.Workspace, id, args, env, extra, true, cgroup))
}

// CleanupAgent releases an Agent Box bundle after its returned command has exited.
func (m *Manager) CleanupAgent(ctx context.Context, taskID string) error {
	if !validID(taskID) {
		return errors.New("invalid task ID")
	}
	id := key(taskID, "agent")
	dir := filepath.Join(m.cfg.StateDir, id)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var deleteErr error
	if _, err := os.Stat(filepath.Join(dir, "oci", id)); err == nil {
		_, deleteErr = outputCommand(ctx, m.cfg.Crun, "--root", filepath.Join(dir, "oci"), "--cgroup-manager=cgroupfs", "delete", "--force", id)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Remnants can outlive the crun process or its OCI state record.
	if killErr := killGroup(ctx, filepath.Join(m.cfg.AgentCgroup, id)); killErr != nil {
		return fmt.Errorf("clean up Agent Box: %w", errors.Join(deleteErr, killErr))
	}
	return os.RemoveAll(dir)
}
