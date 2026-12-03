package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

type virtualMachine struct {
	node             *Node
	socket, fsSocket string
	fsGroup          string
	fsCmd            *exec.Cmd
	fsState          *sandboxProcess
	client           *http.Client
}

func (m *Manager) startVM(ctx context.Context, n *Node) error {
	m.mu.Lock()
	m.nextCID++
	cid := m.nextCID
	m.mu.Unlock()
	if cid < 3 {
		return errors.New("guest context IDs exhausted")
	}
	vm := &virtualMachine{node: n, socket: filepath.Join(n.dir, "vmm.sock"), fsSocket: filepath.Join(n.dir, "fs.sock"), fsGroup: filepath.Join(n.group, "virtiofs")}
	n.vm = vm
	n.diagnostics.onPanic = func() { n.fail(errors.New("guest kernel panicked")) }
	if err := m.startFilesystem(ctx, vm, false); err != nil {
		return err
	}
	c := m.cfg
	for _, path := range []string{c.BaseImage, c.RuntimesImage, c.Kernel, c.L3Kernel, n.spec.Kernel} {
		if strings.ContainsAny(path, ",\n\r") {
			return errors.New("VM asset path contains a delimiter")
		}
	}
	cmdline := "console=ttyS0 quiet devtmpfs.mount=0 root=/dev/pmem0 rootfstype=erofs rootflags=dax=always rootwait ro init=/sbin/sbox-guest panic=-1 pci=realloc"
	if n.network != nil {
		cmdline += " ip=" + n.network.addr + ":::255.255.255.0::eth0:off sbox.proxyport=" + n.network.port()
	}
	var cmd *exec.Cmd
	if n.spec.Level == "L2" {
		vhost := filepath.Join(n.dir, "vsock.sock")
		n.transport = dialCHV(vhost)
		transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dialUnix(vm.socket)(ctx) }}
		vm.client = &http.Client{Transport: transport}
		args := []string{"--api-socket", "path=" + vm.socket, "--kernel", c.Kernel, "--cmdline", cmdline,
			"--cpus", "boot=1", "--memory", "size=128M,shared=on,thp=off", "--serial", "tty", "--console", "off",
			"--pmem", "file=" + c.BaseImage + ",discard_writes=on,id=base", "--vsock", fmt.Sprintf("cid=%d,socket=%s", cid, vhost),
			"--fs", "tag=workspace,id=workspace,socket=" + vm.fsSocket + ",num_queues=1,queue_size=128"}
		if c.RuntimesImage != "" {
			args = append(args, "--pmem", "file="+c.RuntimesImage+",discard_writes=on,id=runtimes")
		}
		if n.network != nil {
			args = append(args, "--net", "tap="+n.network.dev+",mac="+n.network.mac)
			args = append([]string{"netns", "exec", n.network.task.ns, c.CloudHypervisor}, args...)
			cmd = trustedCommand("ip", args...)
		} else {
			cmd = trustedCommand(c.CloudHypervisor, args...)
		}
	} else {
		kernel := c.L3Kernel
		if n.spec.Kernel != "" {
			kernel = n.spec.Kernel
		}
		if err := requireFile(kernel, 0); err != nil {
			return err
		}
		n.transport = dialVSock(cid)
		const ramMiB = 256
		args := []string{"-no-user-config", "-nodefaults", "-display", "none", "-no-reboot", "-nic", "none",
			"-machine", "q35,accel=kvm,memory-backend=ram", "-cpu", "host", "-smp", "1",
			"-object", fmt.Sprintf("memory-backend-memfd,id=ram,size=%dM,share=on", ramMiB),
			"-kernel", kernel, "-append", cmdline, "-serial", "stdio",
			"-qmp", "unix:" + vm.socket + ",server=on,wait=off",
			"-chardev", "socket,id=workspace,path=" + vm.fsSocket,
			"-device", "vhost-user-fs-pci,chardev=workspace,tag=workspace,queue-size=128",
			"-device", fmt.Sprintf("vhost-vsock-pci,guest-cid=%d", cid),
			"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny"}
		if c.L3Debug {
			args = append(args, "-gdb", "unix:"+filepath.Join(n.dir, "gdb.sock")+",server=on,wait=off")
		}
		maxMemory := int64(ramMiB << 20)
		slots := 0
		for i, image := range []string{c.BaseImage, c.RuntimesImage} {
			if image == "" {
				continue
			}
			info, err := os.Stat(image)
			if err != nil {
				return err
			}
			if info.Size() == 0 || info.Size()%(2<<20) != 0 {
				return fmt.Errorf("pmem image %s requires 2 MiB alignment", image)
			}
			id := fmt.Sprintf("pmem%d", i)
			maxMemory += info.Size()
			slots++
			args = append(args, "-object", fmt.Sprintf("memory-backend-file,id=%s,mem-path=%s,size=%d,share=on,readonly=on,rom=on", id, image, info.Size()),
				"-device", "virtio-pmem-pci,memdev="+id)
		}
		args = append(args, "-m", fmt.Sprintf("%dM,slots=%d,maxmem=%dM", ramMiB, slots, maxMemory>>20))
		if n.network != nil {
			args = append(args, "-netdev", "tap,id=lab,ifname="+n.network.dev+",script=no,downscript=no", "-device", "virtio-net-pci,netdev=lab,mac="+n.network.mac)
			args = append([]string{"netns", "exec", n.network.task.ns, c.QEMU}, args...)
			cmd = trustedCommand("ip", args...)
		} else {
			cmd = trustedCommand(c.QEMU, args...)
		}
	}
	cmd.Stdout, cmd.Stderr = &n.diagnostics, &n.diagnostics
	_, err := n.start(cmd)
	return err
}

func (m *Manager) startFilesystem(ctx context.Context, vm *virtualMachine, expectedExit bool) error {
	if err := os.Mkdir(vm.fsGroup, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	for _, path := range []string{vm.fsSocket, vm.fsSocket + ".pid"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// The privileged Rust daemon uses its own PID/mount/network namespaces.
	// Use FUSE ID translation here because kernel uid-map flags are rootless-only.
	args := []string{"--socket-path=" + vm.fsSocket, "--shared-dir=" + vm.node.spec.Workspace,
		"--sandbox=namespace", "--cache=never", "--inode-file-handles=never", "--thread-pool-size=0", "--rlimit-nofile=4096"}
	for _, item := range []struct {
		flag   string
		taskID int
	}{{"--translate-uid", m.cfg.HostUID}, {"--translate-gid", m.cfg.HostGID}} {
		args = append(args, fmt.Sprintf("%s=map:0:%d:1", item.flag, sandboxRootUID),
			fmt.Sprintf("%s=map:1000:%d:1", item.flag, item.taskID), item.flag+"=forbid-guest:1:999",
			item.flag+"=forbid-guest:1001:4294966294")
	}
	cmd := trustedCommand(m.cfg.Virtiofsd, args...)
	if vm.node.spec.SourceReadOnly {
		// A private mount namespace exposes this read-only submount only to
		// this node's filesystem server. The workspace root is sticky and its
		// src anchor is owned by the mapped supervisor, not compute users.
		args = append([]string{"--mount", "--propagation", "private", "--", "sh", "-ec", `mount --bind "$1" "$1"; mount -o remount,bind,ro,nosuid,nodev "$1"; shift; exec "$@"`, "sbox-export", filepath.Join(vm.node.spec.Workspace, "src"), m.cfg.Virtiofsd}, args...)
		cmd = trustedCommand("unshare", args...)
	}

	cmd.Stdout, cmd.Stderr = &vm.node.diagnostics, &vm.node.diagnostics
	state, err := vm.node.startInGroup(cmd, vm.fsGroup, expectedExit)
	if err != nil {
		return err
	}
	vm.fsCmd, vm.fsState = cmd, state
	return waitSocket(ctx, vm.fsSocket, state.done)
}

func (v *virtualMachine) expectFilesystemExit(expected bool) bool {
	v.node.stateMu.Lock()
	defer v.node.stateMu.Unlock()
	if _, alive := v.node.processes[v.fsCmd]; !alive {
		return false
	}
	v.fsState.expected = expected
	return true
}

func (v *virtualMachine) delete(ctx context.Context) error {
	err := v.api(ctx, "vm.delete", nil)
	var reply *vmAPIError
	if errors.As(err, &reply) && reply.code == http.StatusNotFound {
		return nil
	}
	return err
}

func dialCHV(path string) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		conn, err := dialUnix(path)(ctx)
		if err != nil {
			return nil, err
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			deadline = time.Now().Add(2 * time.Second)
		}
		conn.SetDeadline(deadline)
		if _, err = fmt.Fprintf(conn, "CONNECT %d\n", guestPort); err == nil {
			var text strings.Builder
			for text.Len() < 32 {
				var buf [1]byte
				if _, err = io.ReadFull(conn, buf[:]); err != nil {
					break
				}
				if buf[0] == '\n' {
					if _, parseErr := strconv.ParseUint(strings.TrimPrefix(text.String(), "OK "), 10, 32); strings.HasPrefix(text.String(), "OK ") && parseErr == nil {
						conn.SetDeadline(time.Time{})
						return conn, nil
					}
					break
				}
				text.WriteByte(buf[0])
			}
			if err == nil {
				err = errors.New("Cloud Hypervisor vsock handshake failed")
			}
		}
		conn.Close()
		return nil, err
	}
}

const afVSock = 40

type vsockAddress struct {
	Family, Reserved uint16
	Port, CID        uint32
	Flags            byte
	Zero             [3]byte
}

type pollDescriptor struct {
	FD              int32
	Events, Revents int16
}

type vsockConn struct {
	*os.File
	cid uint32
}

type vsockAddr string

func (v vsockAddr) String() string        { return string(v) }
func (v vsockAddr) Network() string       { return "vsock" }
func (c *vsockConn) LocalAddr() net.Addr  { return vsockAddr("2") }
func (c *vsockConn) RemoteAddr() net.Addr { return vsockAddr(fmt.Sprintf("%d:%d", c.cid, guestPort)) }

func dialVSock(cid uint32) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fd, err := syscall.Socket(afVSock, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		connected := false
		defer func() {
			if !connected {
				syscall.Close(fd)
			}
		}()
		address := vsockAddress{Family: afVSock, Port: guestPort, CID: cid}
		_, _, errno := syscall.Syscall(syscall.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&address)), unsafe.Sizeof(address))
		if errno != 0 && errno != syscall.EINPROGRESS {
			return nil, errno
		}
		for errno == syscall.EINPROGRESS {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			duration := 15 * time.Millisecond
			if deadline, ok := ctx.Deadline(); ok {
				duration = max(0, min(duration, time.Until(deadline)))
			}
			t := syscall.NsecToTimespec(duration.Nanoseconds())
			poll := pollDescriptor{FD: int32(fd), Events: 4}
			count, _, pollErr := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&poll)), 1, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
			if pollErr == syscall.EINTR {
				continue
			}
			if pollErr != 0 {
				return nil, pollErr
			}
			if count == 0 {
				continue
			}
			status, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_ERROR)
			if err != nil {
				return nil, err
			}
			if status != 0 {
				return nil, syscall.Errno(status)
			}
			break
		}
		connected = true
		return &vsockConn{os.NewFile(uintptr(fd), "vsock"), cid}, nil
	}
}

type vmAPIError struct {
	code    int
	details string
}

func (e *vmAPIError) Error() string { return e.details }

func (v *virtualMachine) api(ctx context.Context, endpoint string, value any) error {
	var body io.Reader
	if value != nil {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://cloud-hypervisor/api/v1/"+endpoint, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		_, err := io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		return err
	}
	line, _ := bufio.NewReader(io.LimitReader(response.Body, 4096)).ReadString('\n')
	return &vmAPIError{code: response.StatusCode, details: fmt.Sprintf("Cloud Hypervisor %s returned %s: %s", endpoint, response.Status, strings.TrimSpace(line))}
}
