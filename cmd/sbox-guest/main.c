#define _GNU_SOURCE
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <grp.h>
#include <limits.h>
#include <linux/audit.h>
#include <linux/filter.h>
#include <linux/seccomp.h>
#include <linux/vm_sockets.h>
#include <net/if.h>
#include <netinet/in.h>
#include <poll.h>
#include <pthread.h>
#include <pty.h>
#include <signal.h>
#include <stdbool.h>
#include <stdint.h>
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/mount.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/time.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define HEAD_SIZE 8192
#define TAIL_SIZE 24576
#define FRAME_SIZE 65536
#define MAX_ARGS 256
#define EXEC_LIMIT 24
#define CLIENT_LIMIT 64
#define GUEST_PORT 1024
#ifndef EXEC_UID
#define EXEC_UID 1000
#endif
#define MODEL_PORT 8174

struct request {
    char *op, *id;
    char *argv[MAX_ARGS+1];
    int timeout_ms;
};
struct capture {
    unsigned char head[HEAD_SIZE], tail[TAIL_SIZE];
    uint64_t bytes;
};
struct execution {
    char id[81];
    pid_t pid;
    bool cancelled;
    bool cleanup_failed;
};
static struct execution active[EXEC_LIMIT];
static struct { char id[81]; uint64_t at; } cancellations[128];
static size_t next_cancellation;
static pthread_mutex_t state_lock = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t state_change = PTHREAD_COND_INITIALIZER;
static size_t clients;
static bool vm_mode, workspace_mounted;
static const char *workspace = "/workspace";

static uint64_t millis(void) {
    struct timespec now;
    clock_gettime(CLOCK_MONOTONIC, &now);
    return (uint64_t)now.tv_sec * 1000 + now.tv_nsec / 1000000;
}

static int write_all(int fd, const void *data, size_t count) {
    const unsigned char *p = data;
    while (count) {
        ssize_t n = write(fd, p, count);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return -1;
        p += n;
        count -= (size_t)n;
    }
    return 0;
}

static void skip_space(char **p) {
    while (**p == ' ' || **p == '\t' || **p == '\r') ++*p;
}

static bool unicode_unit(char **p, unsigned *value) {
    *value = 0;
    for (int i = 0; i < 4; i++) {
        char digit = **p;
        if (digit >= '0' && digit <= '9') digit -= '0';
        else if (digit >= 'A' && digit <= 'F') digit -= 'A' - 10;
        else if (digit >= 'a' && digit <= 'f') digit -= 'a' - 10;
        else return false;
        *value = *value * 16 + (unsigned)digit;
        ++*p;
    }
    return true;
}

static int utf8_span(const unsigned char *s, size_t n) {
    unsigned a = s[0];
    if (a < 0x80) return 1;
    if (a < 0xc2 || a > 0xf4 || n < 2 || (s[1] & 0xc0) != 0x80) return 0;
    if (a < 0xe0) return 2;
    if (n < 3 || (s[2] & 0xc0) != 0x80 || (a == 0xe0 && s[1] < 0xa0) || (a == 0xed && s[1] > 0x9f)) return 0;
    if (a < 0xf0) return 3;
    if (n < 4 || (s[3] & 0xc0) != 0x80 || (a == 0xf0 && s[1] < 0x90) || (a == 0xf4 && s[1] > 0x8f)) return 0;
    return 4;
}

static bool parse_string(char **p, char **value) {
    skip_space(p);
    if (**p != '"') return false;
    *value = ++*p;
    char *out = *value;
    while (**p && **p != '"') {
        unsigned char c = (unsigned char)*(*p)++;
        if (c < 32) return false;
        if (c != '\\') {
            if (c < 128) *out++ = (char)c;
            else {
                const unsigned char *first = (const unsigned char *)*p - 1;
                int span = utf8_span(first, strnlen((const char *)first, 4));
                if (!span) return false;
                memmove(out, first, (size_t)span);
                out += span;
                *p += span - 1;
            }
            continue;
        }
        c = (unsigned char)**p;
        if (!c) return false;
        ++*p;
        switch (c) {
            case '\\': case '/': case '"': *out++ = (char)c; break;
            case 'b': *out++ = '\b'; break;
            case 'f': *out++ = '\f'; break;
            case 'n': *out++ = '\n'; break;
            case 'r': *out++ = '\r'; break;
            case 't': *out++ = '\t'; break;
            case 'u': {
                unsigned cp;
                if (!unicode_unit(p, &cp) || !cp) return false;
                if (cp >= 0xd800 && cp <= 0xdbff) {
                    unsigned low;
                    if ((*p)[0] != '\\' || (*p)[1] != 'u') return false;
                    *p += 2;
                    if (!unicode_unit(p, &low) || low < 0xdc00 || low > 0xdfff) return false;
                    cp = 0x10000 + ((cp - 0xd800) << 10) + (low - 0xdc00);
                } else if (cp >= 0xdc00 && cp <= 0xdfff) return false;
                if (cp < 0x80) {
                    *out++ = (char)cp;
                } else if (cp < 0x800) {
                    *out++ = (char)(0xc0 | (cp >> 6));
                    *out++ = (char)(0x80 | (cp & 63));
                } else {
                    if (cp >= 0x10000) {
                        *out++ = (char)(0xf0 | (cp >> 18));
                        *out++ = (char)(0x80 | ((cp >> 12) & 63));
                    } else {
                        *out++ = (char)(0xe0 | (cp >> 12));
                    }
                    *out++ = (char)(0x80 | ((cp >> 6) & 63));
                    *out++ = (char)(0x80 | (cp & 63));
                }
                break;
            }
            default: return false;
        }
    }
    if (**p != '"') return false;
    ++*p;
    *out = 0;
    return true;
}

static bool parse_request(char *p, struct request *req) {
    bool has_argv = false, has_timeout = false;
    skip_space(&p);
    if (*p++ != '{') return false;
    for (;;) {
        char *key;
        if (!parse_string(&p, &key)) return false;
        skip_space(&p);
        if (*p++ != ':') return false;
        skip_space(&p);
        if (!strcmp(key, "op") && !req->op) {
            if (!parse_string(&p, &req->op)) return false;
        } else if (!strcmp(key, "id") && !req->id) {
            if (!parse_string(&p, &req->id)) return false;
        } else if (!strcmp(key, "argv") && !has_argv) {
            has_argv = true;
            if (*p++ != '[') return false;
            for (size_t i = 0; i < MAX_ARGS; i++) {
                if (!parse_string(&p, &req->argv[i])) return false;
                skip_space(&p);
                if (*p == ']') break;
                if (*p++ != ',') return false;
            }
            if (*p++ != ']') return false;
        } else if (!strcmp(key, "timeout_ms") && !has_timeout) {
            has_timeout = true;
            if (*p < '0' || *p > '9' || (*p == '0' && p[1] >= '0' && p[1] <= '9')) return false;
            char *end;
            long limit = strtol(p, &end, 10);
            if (limit < 0 || limit > 86400000) return false;
            req->timeout_ms = (int)limit;
            p = end;
        } else return false;
        skip_space(&p);
        if (*p == '}') break;
        if (*p++ != ',') return false;
    }
    ++p;
    skip_space(&p);
    return !*p && req->op;
}

static bool token(const char *s) {
    if (!s || !*s || strlen(s) > 80) return false;
    for (; *s; ++s) {
        if ((*s < 'a' || *s > 'z') && (*s < 'A' || *s > 'Z') &&
            (*s < '0' || *s > '9') && *s != '_' && *s != '-') return false;
    }
    return true;
}

static void json_string(FILE *out, const unsigned char *data, size_t n) {
    fputc('"', out);
    while (n) {
        unsigned char c = *data;
        int span = utf8_span(data, n);
        if (c == '"' || c == '\\') fprintf(out, "\\%c", c);
        else if (c < 32 || !span) fprintf(out, "\\u%04x", c);
        else fwrite(data, 1, (size_t)span, out);
        if (!span) span = 1;
        data += span;
        n -= (size_t)span;
    }
    fputc('"', out);
}

static void respond_error(FILE *out, const char *error) {
    fputs("{\"ok\":false,\"error\":", out);
    json_string(out, (const unsigned char *)error, strlen(error));
    fputs("}\n", out);
}

static void capture_bytes(struct capture *cap, const unsigned char *data, size_t n) {
    if (cap->bytes < HEAD_SIZE) {
        size_t head = HEAD_SIZE - (size_t)cap->bytes;
        if (head > n) head = n;
        memcpy(cap->head + cap->bytes, data, head);
        cap->bytes += head;
        data += head;
        n -= head;
    }
    while (n) {
        size_t offset = (size_t)((cap->bytes - HEAD_SIZE) % TAIL_SIZE);
        size_t part = TAIL_SIZE - offset;
        if (part > n) part = n;
        memcpy(cap->tail + offset, data, part);
        cap->bytes += part;
        data += part;
        n -= part;
    }
}

static void execution_result(FILE *out, struct capture *cap, const char *id,
                             int status, uint64_t elapsed, bool cancelled, bool timed_out) {
    size_t head = cap->bytes < HEAD_SIZE ? (size_t)cap->bytes : HEAD_SIZE;
    size_t tail = cap->bytes - head > TAIL_SIZE ? TAIL_SIZE : (size_t)(cap->bytes - head);
    size_t offset = tail ? (size_t)((cap->bytes - head - tail) % TAIL_SIZE) : 0;
    unsigned char ordered[TAIL_SIZE];
    size_t first = TAIL_SIZE - offset;
    if (first > tail) first = tail;
    memcpy(ordered, cap->tail + offset, first);
    memcpy(ordered + first, cap->tail, tail - first);
    int exit_code = WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status);
    fprintf(out, "{\"ok\":true,\"id\":\"%s\",\"exit_code\":%d,\"duration_ms\":%llu,"
                 "\"bytes\":%llu,\"tail_offset\":%llu,\"log_path\":\"/workspace/.sbox/logs/%s.log\","
                 "\"cancelled\":%s,\"timed_out\":%s,\"truncated\":%s,\"head\":",
            id, exit_code, (unsigned long long)elapsed, (unsigned long long)cap->bytes,
            (unsigned long long)(cap->bytes - tail), id, cancelled ? "true" : "false",
            timed_out ? "true" : "false", cap->bytes > head + tail ? "true" : "false");
    json_string(out, cap->head, head);
    fputs(",\"tail\":", out);
    json_string(out, ordered, tail);
    fputs("}\n", out);
}

static int safe_directory(int parent, const char *name) {
    if (mkdirat(parent, name, 0755) && errno != EEXIST) return -1;
    return openat(parent, name, O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
}

static int open_log(const char *id) {
    int root = open(workspace, O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (root < 0) return -1;
    int metadata = safe_directory(root, ".sbox");
    close(root);
    if (metadata < 0) return -1;
    int logs = safe_directory(metadata, "logs");
    close(metadata);
    if (logs < 0) return -1;
    char name[85];
    snprintf(name, sizeof(name), "%s.log", id);
    int log = openat(logs, name, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0644);
    close(logs);
    return log;
}

#if defined(__x86_64__)
#define GUEST_ARCH AUDIT_ARCH_X86_64
#define DISALLOW_X32 BPF_JUMP(BPF_JMP|BPF_JGE|BPF_K, 0x40000000, 0, 1), BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_KILL_PROCESS),
#elif defined(__aarch64__)
#define GUEST_ARCH AUDIT_ARCH_AARCH64
#define DISALLOW_X32
#else
#error Unsupported guest seccomp architecture
#endif
#define DENY(syscall) BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, SYS_##syscall, 0, 1), BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO | EPERM)

static int restrict_command(void) {
    struct sock_filter rules[] = {
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, arch)),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, GUEST_ARCH, 1, 0),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_KILL_PROCESS),
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, nr)),
        DISALLOW_X32
        DENY(setsid), DENY(setpgid), DENY(setns), DENY(unshare), DENY(ptrace),
        DENY(pidfd_getfd), DENY(bpf), DENY(perf_event_open), DENY(userfaultfd),
        DENY(io_uring_setup), DENY(keyctl), DENY(mount), DENY(umount2),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, SYS_socket, 0, 4),
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, args[0])),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, AF_VSOCK, 1, 0),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, AF_PACKET, 0, 1),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO | EPERM),
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, nr)),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, SYS_clone3, 0, 1),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO | ENOSYS),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, SYS_clone, 0, 3),
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, args[0])),
        BPF_JUMP(BPF_JMP|BPF_JSET|BPF_K, 0x7e020080, 0, 1),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO | EPERM),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ALLOW),
    };
    struct sock_fprog filter = {.len = sizeof(rules) / sizeof(rules[0]), .filter = rules};
    if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)) return -1;
    return prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, &filter);
}

static int drop_identity(void) {
    if (geteuid() != 0) { errno = EPERM; return -1; }
    if (setgroups(0, NULL) && errno != EPERM) return -1;
    if (setresgid(EXEC_UID, EXEC_UID, EXEC_UID)) return -1;
    return setresuid(EXEC_UID, EXEC_UID, EXEC_UID);
}

/* Filled once at boot from trusted OCI configuration or kernel command line. */
static char proxy_http[64], proxy_https[64];
static void configure_proxy(void) {
    const char *port = getenv("SBOX_PROXY_PORT");
    char line[4096] = {0};
    if (!port && vm_mode) {
        FILE *cmdline = fopen("/proc/cmdline", "r");
        if (cmdline) {
            if (fgets(line, sizeof(line), cmdline)) {
                const char *arg = strstr(line, " sbox.proxyport=");
                if (arg) port = arg + strlen(" sbox.proxyport=");
            }
            fclose(cmdline);
        }
    }
    if (!port) return;
    char *end = NULL;
    long number = strtol(port, &end, 10);
    if (number < 8102 || number > 8354 || (*end && *end != ' ' && *end != '\n')) return;
    snprintf(proxy_http, sizeof(proxy_http), "http_proxy=http://10.82.0.1:%ld", number);
    snprintf(proxy_https, sizeof(proxy_https), "https_proxy=http://10.82.0.1:%ld", number);
}

static void command_child(char **argv, int output_fd) {
    char *const env[] = {
        "PATH=/opt/runtimes/bin:/usr/local/bin:/usr/bin:/bin", "HOME=/workspace", "LANG=C.UTF-8", proxy_http[0] ? proxy_http : NULL, proxy_https[0] ? proxy_https : NULL, NULL
    };
    int input = open("/dev/null", O_RDONLY | O_CLOEXEC);
    if (input < 0 || setpgid(0, 0) || dup2(input, STDIN_FILENO) < 0 ||
        dup2(output_fd, STDOUT_FILENO) < 0 || dup2(output_fd, STDERR_FILENO) < 0 ||
        drop_identity() || chdir(workspace) || restrict_command()) {
        static const char failed[] = "sbox-guest: command isolation setup failed\n";
        (void)write_all(output_fd, failed, sizeof(failed) - 1);
        _exit(126);
    }
    struct sigaction action = {.sa_handler = SIG_DFL};
    sigaction(SIGPIPE, &action, NULL);
    if (strchr(argv[0], '/')) {
        execve(argv[0], argv, env);
    } else {
        const char *paths[] = {"/opt/runtimes/bin", "/usr/local/bin", "/usr/bin", "/bin"};
        char path[PATH_MAX];
        for (size_t i = 0; i < sizeof(paths) / sizeof(paths[0]); i++) {
            int len = snprintf(path, sizeof(path), "%s/%s", paths[i], argv[0]);
            if (len > 0 && len < (int)sizeof(path)) execve(path, argv, env);
        }
    }
    static const char failed[] = "sbox-guest: could not exec command\n";
    (void)write_all(STDERR_FILENO, failed, sizeof(failed) - 1);
    _exit(127);
}

static struct execution *find_exec(const char *id) {
    for (size_t i = 0; i < EXEC_LIMIT; i++) {
        if (active[i].id[0] && !strcmp(active[i].id, id)) return &active[i];
    }
    return NULL;
}

static struct execution *reserve_exec(const char *id) {
    if (find_exec(id)) return NULL;
    uint64_t now = millis();
    for (size_t i = 0; i < sizeof(cancellations) / sizeof(cancellations[0]); i++) {
        if (now - cancellations[i].at < 60000 && !strcmp(cancellations[i].id, id)) return NULL;
    }
    for (size_t i = 0; i < EXEC_LIMIT; i++) {
        if (!active[i].id[0]) {
            active[i] = (struct execution){0};
            memcpy(active[i].id, id, strlen(id) + 1);
            return &active[i];
        }
    }
    return NULL;
}

static void execute(FILE *out, struct request *req) {
    struct capture cap = {0};
    int fds[2] = {-1, -1}, log = -1;
    const char *error = NULL;
    pthread_mutex_lock(&state_lock);
    struct execution *slot = workspace_mounted ? reserve_exec(req->id) : NULL;
    if (!slot) {
        pthread_mutex_unlock(&state_lock);
        respond_error(out, "workspace is unmounted, execution is active, or execution limit reached");
        return;
    }
    if (pipe2(fds, O_CLOEXEC) || fcntl(fds[0], F_SETFL, O_NONBLOCK) || (log = open_log(req->id)) < 0) {
        error = strerror(errno);
        goto cleanup_locked;
    }
    pid_t pid = fork();
    if (pid == 0) command_child(req->argv, fds[1]);
    if (pid < 0) {
        error = strerror(errno);
        goto cleanup_locked;
    }
    if (setpgid(pid, pid) && errno != EACCES && errno != ESRCH) {
        error = strerror(errno);
        kill(pid, SIGKILL);
    }
    slot->pid = pid;
    pthread_mutex_unlock(&state_lock);
    close(fds[1]);
    fds[1] = -1;
    uint64_t started = millis();
    uint64_t deadline = started + (req->timeout_ms ? (uint64_t)req->timeout_ms : 30000);
    uint64_t cleanup_deadline = 0;
    bool timed_out = false, ended = false, reaped = false, eof = false;
    int status = 0;
    unsigned char buffer[32768];
    while (true) {
        struct pollfd poller = {.fd = eof ? -1 : fds[0], .events = POLLIN};
        if (poll(&poller, 1, cleanup_deadline ? 2 : 8) < 0 && errno != EINTR) error = strerror(errno);
        if (poller.revents & (POLLIN | POLLHUP)) {
            ssize_t n = read(fds[0], buffer, sizeof(buffer));
            if (n == 0) eof = true;
            if (n > 0 && !error) {
                if (write_all(log, buffer, (size_t)n)) error = strerror(errno);
                else capture_bytes(&cap, buffer, (size_t)n);
            }
        }
        pthread_mutex_lock(&state_lock);
        uint64_t now = millis();
        if (!cleanup_deadline) {
            siginfo_t info = {0};
            if (waitid(P_PID, (id_t)pid, &info, WEXITED | WNOHANG | WNOWAIT) && errno != EINTR) error = strerror(errno);
            ended = info.si_pid == pid;
            timed_out = !ended && !slot->cancelled && now >= deadline;
            if (ended || slot->cancelled || timed_out || error) {
                kill(-pid, SIGKILL);
                cleanup_deadline = now + 2000;
            }
        }
        if (cleanup_deadline) {
            pid_t waited = 0;
            if (!reaped) {
                waited = waitpid(pid, &status, WNOHANG);
                reaped = waited == pid;
            }
            if (reaped) {
                while (waitpid(-pid, NULL, WNOHANG) > 0) {}
                if (eof && kill(-pid, 0) < 0 && errno == ESRCH) break;
            }
            if (now >= cleanup_deadline) {
                error = "execution descendants did not exit";
                slot->cleanup_failed = true;
                break;
            }
        }
        pthread_mutex_unlock(&state_lock);
    }
    bool cancelled = slot->cancelled;
    if (close(log) && !error) error = strerror(errno);
    log = -1;
    if (!error) {
        slot->id[0] = 0;
        pthread_cond_broadcast(&state_change);
        pthread_mutex_unlock(&state_lock);
        close(fds[0]);
        execution_result(out, &cap, req->id, status, millis() - started, cancelled, timed_out);
        return;
    }
cleanup_locked:
    if (!slot->cleanup_failed) slot->id[0] = 0;
    pthread_cond_broadcast(&state_change);
    pthread_mutex_unlock(&state_lock);
    if (log >= 0) close(log);
    if (fds[0] >= 0) close(fds[0]);
    if (fds[1] >= 0) close(fds[1]);
    respond_error(out, error);
}

static void cancel(FILE *out, const char *id) {
    pthread_mutex_lock(&state_lock);
    struct execution *slot = find_exec(id);
    if (!slot) {
        size_t i = next_cancellation++ % (sizeof(cancellations) / sizeof(cancellations[0]));
        memcpy(cancellations[i].id, id, strlen(id) + 1);
        cancellations[i].at = millis();
    }
    if (slot && !slot->cleanup_failed) {
        slot->cancelled = true;
        if (kill(-slot->pid, SIGKILL) && errno != ESRCH) {
            pthread_mutex_unlock(&state_lock);
            respond_error(out, "could not signal execution group");
            return;
        }
        while ((slot = find_exec(id)) && !slot->cleanup_failed) pthread_cond_wait(&state_change, &state_lock);
    }
    pthread_mutex_unlock(&state_lock);
    if (slot) respond_error(out, "execution descendants did not exit");
    else fputs("{\"ok\":true}\n", out);
}

static int mount_workspace(void) {
    return mount("workspace", workspace, "virtiofs", MS_NOSUID | MS_NODEV, NULL);
}

static void workspace_request(FILE *out, const char *op) {
    pthread_mutex_lock(&state_lock);
    for (size_t i = 0; i < EXEC_LIMIT; i++) {
        if (active[i].id[0]) {
            pthread_mutex_unlock(&state_lock);
            respond_error(out, "workspace has active executions");
            return;
        }
    }
    int rc = 0;
    if (!strcmp(op, "unmount") || !strcmp(op, "sync")) {
        if (!workspace_mounted) {
            pthread_mutex_unlock(&state_lock);
            respond_error(out, "workspace is unmounted");
            return;
        }
        int fd = open(workspace, O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        rc = fd < 0 ? -1 : syncfs(fd);
        if (fd >= 0) close(fd);
        if (!rc && !strcmp(op, "unmount")) {
            if (!vm_mode) { errno = ENOTSUP; rc = -1; }
            else rc = umount2(workspace, 0);
            if (!rc) workspace_mounted = false;
        }
    } else if (!workspace_mounted) {
        rc = mount_workspace();
        if (!rc) workspace_mounted = true;
    }
    const char *error = rc ? strerror(errno) : NULL;
    pthread_mutex_unlock(&state_lock);
    if (error) respond_error(out, error);
    else fputs("{\"ok\":true}\n", out);
}

struct flow {
    unsigned char bytes[16384];
    size_t offset, size;
    bool ended;
};

static void pump_pair(int first, int second, bool terminal_stream) {
    int fd[] = {first, second};
    struct flow flow[2] = {0};
    for (int i = 0; i < 2; i++) {
        if (fcntl(fd[i], F_SETFL, O_NONBLOCK)) return;
    }
    while (!(flow[0].ended && flow[1].ended && !flow[0].size && !flow[1].size)) {
        struct pollfd fds[2];
        for (int i = 0; i < 2; i++) {
            short events = 0;
            if (!flow[i].ended && !flow[i].size) events |= POLLIN;
            if (flow[1-i].size) events |= POLLOUT;
            fds[i] = (struct pollfd){events ? fd[i] : -1, events, 0};
        }
        int ready = poll(fds, 2, -1);
        if (ready < 0 && errno == EINTR) continue;
        if (ready <= 0) return;
        for (int i = 0; i < 2; i++) {
            struct flow *in = &flow[i], *out = &flow[1-i];
            if ((fds[i].revents & (POLLIN | POLLHUP | POLLERR)) && !in->size && !in->ended) {
                ssize_t count = read(fd[i], in->bytes, sizeof(in->bytes));
                if (count > 0) {
                    in->size = (size_t)count;
                    in->offset = 0;
                } else if (count == 0 || (errno != EAGAIN && errno != EINTR)) {
                    in->ended = true;
                    if (terminal_stream && (i == 0 || !in->size)) return;
                    shutdown(fd[1-i], SHUT_WR);
                }
            }
            if ((fds[i].revents & (POLLOUT | POLLHUP | POLLERR)) && out->size) {
                ssize_t count = write(fd[i], out->bytes + out->offset, out->size);
                if (count > 0) {
                    out->offset += (size_t)count;
                    out->size -= (size_t)count;
                } else if (count == 0 || (errno != EAGAIN && errno != EINTR)) return;
            }
        }
    }
}

static void terminal_child(int slave, int ready_fd) {
    if (setsid() < 0 || ioctl(slave, TIOCSCTTY, 0) ||
        dup2(slave, STDIN_FILENO) < 0 || dup2(slave, STDOUT_FILENO) < 0 ||
        dup2(slave, STDERR_FILENO) < 0 || drop_identity() || chdir(workspace) || restrict_command()) _exit(126);
    if (write(ready_fd, "1", 1) != 1) _exit(126);
    close(ready_fd);
    struct sigaction action = {.sa_handler = SIG_DFL};
    sigaction(SIGPIPE, &action, NULL);
    char *const args[] = {"sh", "-i", NULL};
    char *const env[] = {"PATH=/opt/runtimes/bin:/usr/local/bin:/usr/bin:/bin", "HOME=/workspace", "LANG=C.UTF-8", "TERM=xterm-256color", proxy_http[0] ? proxy_http : NULL, proxy_https[0] ? proxy_https : NULL, NULL};
    execve("/bin/sh", args, env);
    _exit(127);
}

static void terminal(FILE *out, const char *id) {
    struct winsize size = {.ws_row = 24, .ws_col = 80};
    pthread_mutex_lock(&state_lock);
    struct execution *slot = workspace_mounted ? reserve_exec(id) : NULL;
    if (!slot) {
        pthread_mutex_unlock(&state_lock);
        respond_error(out, "workspace is unmounted, execution is active, or execution limit reached");
        return;
    }
    int master = -1, slave = -1, ready[2] = {-1, -1};
    pid_t pid = -1;
    if (!openpty(&master, &slave, NULL, NULL, &size) &&
        !fcntl(master, F_SETFD, FD_CLOEXEC) && !fcntl(slave, F_SETFD, FD_CLOEXEC) && !pipe2(ready, O_CLOEXEC)) {
        pid = fork();
        if (pid == 0) {
            close(ready[0]);
            close(master);
            terminal_child(slave, ready[1]);
        }
    }
    if (slave >= 0) close(slave);
    if (ready[1] >= 0) close(ready[1]);
    char launched;
    if (pid < 0 || read(ready[0], &launched, 1) != 1) {
        if (pid > 0) {
            kill(pid, SIGKILL);
            while (waitpid(pid, NULL, 0) < 0 && errno == EINTR) {}
        }
        slot->id[0] = 0;
        pthread_cond_broadcast(&state_change);
        pthread_mutex_unlock(&state_lock);
        if (ready[0] >= 0) close(ready[0]);
        if (master >= 0) close(master);
        respond_error(out, "could not start isolated terminal");
        return;
    }
    close(ready[0]);
    slot->pid = pid;
    pthread_mutex_unlock(&state_lock);
    if (fputs("{\"ok\":true}\n", out) >= 0 && !fflush(out)) pump_pair(fileno(out), master, true);
    close(master);
    pthread_mutex_lock(&state_lock);
    kill(-pid, SIGKILL);
    uint64_t deadline = millis() + 2000;
    for (;;) {
        while (waitpid(-pid, NULL, WNOHANG) > 0) {}
        if (kill(-pid, 0) < 0 && errno == ESRCH) {
            slot->id[0] = 0;
            break;
        }
        if (millis() >= deadline) {
            slot->cleanup_failed = true;
            break;
        }
        pthread_mutex_unlock(&state_lock);
        struct timespec step = {.tv_nsec = 1000000};
        nanosleep(&step, NULL);
        pthread_mutex_lock(&state_lock);
    }
    pthread_cond_broadcast(&state_change);
    pthread_mutex_unlock(&state_lock);
}

static bool read_frame(int client, char frame[FRAME_SIZE]) {
    size_t size = 0;
    while (size < FRAME_SIZE) {
        ssize_t n = read(client, frame + size, FRAME_SIZE - size);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return false;
        if (memchr(frame + size, 0, (size_t)n)) return false;
        char *lf = memchr(frame + size, '\n', (size_t)n);
        if (lf) {
            if (lf != frame + size + n - 1) return false;
            *lf = 0;
            return true;
        }
        size += (size_t)n;
    }
    return false;
}

static void *serve(void *value) {
    int client = (int)(intptr_t)value;
    struct timeval timeout = {.tv_sec = 5};
    setsockopt(client, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout));
    setsockopt(client, SOL_SOCKET, SO_SNDTIMEO, &timeout, sizeof(timeout));
    char frame[FRAME_SIZE];
    struct request req = {0};
    bool valid = read_frame(client, frame) && parse_request(frame, &req);
    FILE *out = fdopen(client, "w");
    if (out) {
        if (!valid) respond_error(out, "invalid guest request");
        else if (!strcmp(req.op, "ping")) fputs("{\"ok\":true}\n", out);
        else if (!strcmp(req.op, "exec") && token(req.id) && req.argv[0] && *req.argv[0]) execute(out, &req);
        else if (!strcmp(req.op, "cancel") && token(req.id)) cancel(out, req.id);
        else if (!strcmp(req.op, "term") && token(req.id)) terminal(out, req.id);
        else if (!strcmp(req.op, "sync") || !strcmp(req.op, "unmount") || !strcmp(req.op, "remount")) workspace_request(out, req.op);
        else respond_error(out, "invalid operation or arguments");
        fclose(out);
    } else close(client);
    pthread_mutex_lock(&state_lock);
    clients--;
    pthread_mutex_unlock(&state_lock);
    return NULL;
}

static int unix_socket(const char *path, bool listener) {
    struct sockaddr_un addr = {.sun_family = AF_UNIX};
    if (strlen(path) >= sizeof(addr.sun_path)) { errno = ENAMETOOLONG; return -1; }
    memcpy(addr.sun_path, path, strlen(path) + 1);
    int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;
    int rc = listener ? bind(fd, (struct sockaddr *)&addr, sizeof(addr)) : connect(fd, (struct sockaddr *)&addr, sizeof(addr));
    if (rc) {
        int error = errno;
        close(fd);
        errno = error;
        return -1;
    }
    return fd;
}

static int vsock_listener(void) {
    int fd = socket(AF_VSOCK, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;
    struct sockaddr_vm addr = {.svm_family = AF_VSOCK, .svm_port = GUEST_PORT, .svm_cid = VMADDR_CID_ANY};
    if (bind(fd, (struct sockaddr *)&addr, sizeof(addr))) return -1;
    return fd;
}

static int enable_loopback(void) {
    int fd = socket(AF_INET, SOCK_DGRAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;
    struct ifreq req = {.ifr_name = "lo"};
    int rc = ioctl(fd, SIOCGIFFLAGS, &req);
    if (!rc && !(req.ifr_flags & IFF_UP)) {
        req.ifr_flags |= IFF_UP;
        rc = ioctl(fd, SIOCSIFFLAGS, &req);
    }
    close(fd);
    return rc;
}

static void *relay(void *value) {
    int incoming = (int)(intptr_t)value;
    int upstream = unix_socket("/run/sbox/model.sock", false);
    if (upstream >= 0) {
        pump_pair(incoming, upstream, false);
        close(upstream);
    }
    close(incoming);
    pthread_mutex_lock(&state_lock);
    clients--;
    pthread_mutex_unlock(&state_lock);
    return NULL;
}

static void launch_client(int client, void *(*handler)(void *)) {
    pthread_mutex_lock(&state_lock);
    pthread_t thread;
    if (clients >= CLIENT_LIMIT || pthread_create(&thread, NULL, handler, (void *)(intptr_t)client)) {
        close(client);
    } else {
        clients++;
        pthread_detach(thread);
    }
    pthread_mutex_unlock(&state_lock);
}

static void accept_clients(int listener, void *(*handler)(void *), bool require_host) {
    for (;;) {
        struct sockaddr_vm peer = {0};
        socklen_t length = sizeof(peer);
        int client = accept4(listener, require_host ? (struct sockaddr *)&peer : NULL,
                              require_host ? &length : NULL, SOCK_CLOEXEC);
        if (client < 0 && errno == EINTR) continue;
        if (client < 0) { perror("sbox-guest: accept"); exit(1); }
        if (require_host && peer.svm_cid != VMADDR_CID_HOST) { close(client); continue; }
        launch_client(client, handler);
    }
}

#ifdef SBOX_TEST_CHANNEL
static int serve_test_channel(int gate) {
    for (;;) {
        char mark;
        struct iovec iov = {&mark, 1};
        union { struct cmsghdr alignment; char data[CMSG_SPACE(sizeof(int))]; } control;
        struct msghdr message = {.msg_iov = &iov, .msg_iovlen = 1, .msg_control = control.data, .msg_controllen = sizeof(control.data)};
        ssize_t rc = recvmsg(gate, &message, MSG_CMSG_CLOEXEC);
        if (rc == 0) return 0;
        if (rc < 0 && errno == EINTR) continue;
        if (rc < 0) { perror("guest test channel"); return 1; }
        struct cmsghdr *cmsg = CMSG_FIRSTHDR(&message);
        if (!cmsg || cmsg->cmsg_type != SCM_RIGHTS || cmsg->cmsg_level != SOL_SOCKET || cmsg->cmsg_len != CMSG_LEN(sizeof(int))) return 1;
        int client;
        memcpy(&client, CMSG_DATA(cmsg), sizeof(client));
        launch_client(client, serve);
    }
}
#endif

static int agent(char **argv) {
    bool model = access("/run/sbox/model.sock", F_OK) == 0;
    int listener = -1;
    if (model) {
        if (enable_loopback()) return -1;
        listener = socket(AF_INET, SOCK_STREAM | SOCK_CLOEXEC, 0);
        if (listener < 0) return -1;
        struct sockaddr_in addr = {.sin_family = AF_INET, .sin_port = htons(MODEL_PORT), .sin_addr.s_addr = htonl(INADDR_LOOPBACK)};
        if (bind(listener, (struct sockaddr *)&addr, sizeof(addr)) || listen(listener, 32)) return -1;
    }
    if (drop_identity() || chdir(workspace)) return -1;
    if (model) {
        pid_t pid = fork();
        if (pid < 0) return -1;
        if (!pid) accept_clients(listener, relay, false);
        close(listener);
    }
    execvp(argv[0], argv);
    return -1;
}

static int mounts_for_vm(void) {
    if (mount("devtmpfs", "/dev", "devtmpfs", MS_NOSUID, NULL) ||
        (mkdir("/dev/pts", 0755) && errno != EEXIST) ||
        mount("devpts", "/dev/pts", "devpts", MS_NOSUID | MS_NOEXEC, "mode=0620,ptmxmode=0666") ||
        mount("proc", "/proc", "proc", MS_NOSUID | MS_NOEXEC | MS_NODEV, NULL) ||
        mount("sysfs", "/sys", "sysfs", MS_NOSUID | MS_NOEXEC | MS_NODEV | MS_RDONLY, NULL) ||
        mount("tmpfs", "/tmp", "tmpfs", MS_NOSUID | MS_NODEV, "mode=1777,size=64m") ||
        mount_workspace()) return -1;
    if (access("/dev/pmem1", F_OK) == 0) {
        if (mount("/dev/pmem1", "/opt/runtimes", "erofs", MS_RDONLY | MS_NOSUID | MS_NODEV, "dax=always")) return -1;
    }
    return 0;
}

int main(int argc, char **argv) {
    signal(SIGPIPE, SIG_IGN);
    if (argc >= 3 && !strcmp(argv[1], "--agent")) {
        agent(argv + 2);
        perror("sbox-guest: agent");
        return 1;
    }
    if (geteuid() != 0 || prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)) {
        fputs("sbox-guest requires the sandbox's privileged identity\n", stderr);
        return 1;
    }
#ifdef SBOX_TEST_CHANNEL
    if (argc == 3 && !strcmp(argv[1], "--test-channel")) {
        configure_proxy();
    workspace_mounted = true;
        return serve_test_channel(atoi(argv[2]));
    }
#endif
    int listener;
    if (argc == 1 && getpid() == 1) {
        vm_mode = true;
        if (mounts_for_vm()) { perror("sbox-guest: VM mounts"); return 1; }
        listener = vsock_listener();
    } else if ((argc == 3 || argc == 4) && !strcmp(argv[1], "--unix")) {
        if (argc == 4) workspace = argv[3];
        mode_t saved = umask(0177);
        listener = unix_socket(argv[2], true);
        umask(saved);
    } else {
        fputs("usage: sbox-guest --unix SOCKET [WORKSPACE] | --agent COMMAND [ARG...]\n", stderr);
        return 2;
    }
    configure_proxy();
    workspace_mounted = true;
    if (listener < 0 || listen(listener, CLIENT_LIMIT)) {
        perror("sbox-guest: listen");
        return 1;
    }
    accept_clients(listener, serve, vm_mode);
    return 1;
}
