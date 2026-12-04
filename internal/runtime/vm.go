package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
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
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

type chvInstance struct {
	group         string
	diagnostic    *candidateLog
	socket, vsock string
	ramFile       string
	client        *http.Client
	cmd           *exec.Cmd
	state         *sandboxProcess
}

func chvClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		dial := dialUnix(socket)
		conn, err := dial(ctx)
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
			return conn, err
		}
		// bind(2) publishes the socket before listen(2). Retry only the
		// connection, while no bytes of a mutating VM request have been sent.
		retry, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-retry.Done():
				return nil, err
			case <-ticker.C:
				conn, err = dial(retry)
				if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
					return conn, err
				}
			}
		}
	}}}
}

type virtualMachine struct {
	log              io.Writer
	current          atomic.Pointer[chvInstance]
	node             *Node
	socket, fsSocket string
	fsGroup          string
	fsCmd            *exec.Cmd
	fsState          *sandboxProcess
	client           *http.Client
}

// The EROFS superblock starts at byte 1024. Its 16-byte volume_name starts at
// byte 64 (Linux fs/erofs/erofs_fs.h). The label identifies only the boot ABI.
func guestNetworkArgs(image, address string) (string, error) {
	f, err := os.Open(image)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var header [80]byte
	if _, err = f.ReadAt(header[:], 1024); err != nil {
		return "", err
	}
	if binary.LittleEndian.Uint32(header[0:4]) == 0xe0f5e1e2 && string(bytes.TrimRight(header[64:80], "\x00")) == "SBOX-GUEST-IP1" {
		return " ip=off sbox.ipv4=" + address, nil
	}
	return " ip=" + address + ":::255.255.255.0::eth0:off", nil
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
	primaryGroup := n.group
	if n.spec.Level == "L2" {
		primaryGroup = filepath.Join(n.group, "vm-a")
		vm.fsGroup = filepath.Join(primaryGroup, "virtiofs")
	}
	n.vm = vm
	n.diagnostics.l3 = n.spec.Level == "L3"
	n.diagnostics.onPanic = func(marker string) {
		failure := fmt.Errorf("guest kernel diagnostic: %s", marker)
		if n.spec.Level == "L3" || n.spec.traceBoot || n.spec.traceInitcalls {
			n.failAfterSerialDrain(failure, 300*time.Millisecond)
			return
		}
		n.fail(failure)
	}
	// The filesystem server only needs the prepared workspace and cgroup.
	// It can enter its private namespaces while the host provisions the TAP.
	var ram string
	startupJobs := 2
	if n.spec.Level == "L2" && !m.cfg.AnonymousRAM {
		startupJobs++
	}
	if err := runParallel(startupJobs, func(i int) error {
		if i == 2 {
			if err := m.prepareRAMDirectory(ctx, n); err != nil {
				return err
			}
			var err error
			ram, err = newGuestRAM(n.ramDir, "")
			n.bootPhase("guest RAM ready")
			return err
		}
		if i == 0 {
			err := m.attachNetwork(ctx, n)
			n.bootPhase("network ready")
			return err
		}
		err := m.startFilesystem(ctx, vm, false)
		n.bootPhase("virtiofsd ready")
		return err
	}); err != nil {
		return err
	}
	c := m.cfg
	for _, path := range []string{c.BaseImage, c.RuntimesImage, c.Kernel, c.L3Kernel, n.spec.Kernel} {
		if strings.ContainsAny(path, ",\n\r") {
			return errors.New("VM asset path contains a delimiter")
		}
	}
	cmdline := "console=ttyS0 quiet devtmpfs.mount=0 root=/dev/pmem0 rootfstype=erofs rootflags=dax=always rootwait ro init=/sbin/sbox-guest panic=-1 pci=realloc"
	if n.spec.Level == "L3" {
		cmdline = strings.Replace(cmdline, " quiet ", " ", 1)
	}
	if n.spec.traceBoot || n.spec.traceInitcalls {
		// PID 1 reads initcall timings from /dev/kmsg. Synchronous serial
		// output would add a VM exit for each byte to the measured boot.
		cmdline += " printk.time=1"
	}
	if n.spec.traceInitcalls {
		cmdline += " initcall_debug"
	}
	if n.spec.traceBoot {
		cmdline += " sbox.boot-report=1"
	}
	if n.network != nil {
		networkArgs, err := guestNetworkArgs(c.BaseImage, n.network.addr)
		if err != nil {
			return err
		}
		cmdline += networkArgs + " sbox.proxyport=" + n.network.port()
	}
	var cmd *exec.Cmd
	if n.spec.Level == "L2" {
		// This 128 MiB, 4 KiB-page VM often has free runs shorter than a
		// 2 MiB pageblock after restore. Report 64 KiB runs to virtio-balloon.
		cmdline += " page_reporting.page_reporting_order=4"
		vhost := filepath.Join(n.dir, "vsock.sock")
		vm.client = chvClient(vm.socket)
		vm.log = &candidateLog{node: n, active: true}
		vm.current.Store(&chvInstance{diagnostic: vm.log.(*candidateLog), group: primaryGroup, socket: vm.socket, vsock: vhost, client: vm.client, ramFile: ram})
		n.transport = func(ctx context.Context) (net.Conn, error) { return dialCHV(dialUnix(vm.current.Load().vsock))(ctx) }
		args := []string{"--api-socket", "path=" + vm.socket, "--kernel", c.Kernel, "--cmdline", cmdline,
			"--cpus", "boot=1", "--balloon", "size=0,free_page_reporting=on", "--serial", "tty", "--console", "off",
			"--pmem", "file=" + c.BaseImage + ",discard_writes=on,id=base", "--vsock", fmt.Sprintf("cid=%d,socket=%s", cid, vhost),
			"--fs", "tag=workspace,id=workspace,socket=" + vm.fsSocket + ",num_queues=1,queue_size=128"}
		if ram == "" {
			args = append(args, "--memory", "size=128M,shared=on,thp=off")
		} else {
			args = append(args, "--memory", "size=0,shared=on,thp=off", "--memory-zone", "id="+ramZone+",size=128M,shared=on,file="+ram)
		}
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
	if vm.log == nil {
		vm.log = &n.diagnostics
	}
	cmd.Stdout, cmd.Stderr = vm.log, vm.log
	state, err := n.startInGroup(cmd, primaryGroup, false)
	n.bootPhase("VMM launched")
	if cur := vm.current.Load(); err == nil && cur != nil {
		cur.cmd = cmd
		cur.state = state
	}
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

	output := vm.log
	if output == nil {
		output = &vm.node.diagnostics
	}
	cmd.Stdout, cmd.Stderr = output, output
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

func dialCHV(dial func(context.Context) (net.Conn, error)) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		conn, err := connectCHV(ctx, dial)
		if !chvConnectionInterrupted(err) {
			return conn, err
		}
		// A parked or replaced VMM can drop a connection in its vsock
		// handshake. Only CONNECT has been sent at this boundary, so retry
		// within a short deadline before allowing an application request.
		retry, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-retry.Done():
				return nil, err
			case <-ticker.C:
				conn, err = connectCHV(retry, dial)
				if !chvConnectionInterrupted(err) {
					return conn, err
				}
			}
		}
	}
}

func chvConnectionInterrupted(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, io.EOF)
}

func connectCHV(ctx context.Context, dial func(context.Context) (net.Conn, error)) (connected net.Conn, err error) {
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			conn.Close()
		}
	}()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(2 * time.Second)
	}
	if err = conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if _, err = io.WriteString(conn, "CONNECT 1024\n"); err != nil {
		return nil, err
	}
	if connected, err = readCHVHandshake(conn); err != nil {
		return nil, err
	}
	if err = connected.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return connected, nil
}

type prefixedConn struct {
	net.Conn
	prefix *bytes.Reader
}

func (c *prefixedConn) Read(p []byte) (int, error) {
	if c.prefix.Len() > 0 {
		return c.prefix.Read(p)
	}
	return c.Conn.Read(p)
}

// CHV sends a short ASCII acknowledgement before switching to raw guest
// traffic. Preserve any coalesced guest bytes; reject incomplete or long lines.
func readCHVHandshake(conn net.Conn) (net.Conn, error) {
	var buf [32]byte
	for used := 0; used < len(buf); {
		n, err := conn.Read(buf[used:])
		if n > 0 {
			used += n
			if at := bytes.IndexByte(buf[:used], '\n'); at >= 0 {
				port, ok := strings.CutPrefix(string(buf[:at]), "OK ")
				if _, e := strconv.ParseUint(port, 10, 32); !ok || e != nil {
					break
				}
				if at+1 < used {
					return &prefixedConn{conn, bytes.NewReader(buf[at+1 : used])}, nil
				}
				return conn, nil
			}
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
	return nil, errors.New("Cloud Hypervisor vsock handshake failed")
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
	return chvAPI(ctx, v.client, endpoint, value)
}
func chvAPI(ctx context.Context, client *http.Client, endpoint string, value any) error {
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
	response, err := client.Do(req)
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
