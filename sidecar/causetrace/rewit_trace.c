// librewit_trace.dylib — Zero-dependency macOS dyld interposer for rewit
// runtime causality tracing (files read/written, getenv keys, subprocesses,
// network/unix connects). Links only /usr/lib/libSystem.B.dylib.
//
// Build:
//   clang -dynamiclib -O2 -Wall -Wextra -fvisibility=hidden \
//     -o bin/librewit_trace.dylib sidecar/causetrace/rewit_trace.c

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <os/lock.h>
#include <pthread.h>
#include <spawn.h>
#include <stdarg.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <unistd.h>

#define DYLD_INTERPOSE(_replacement, _replacee) \
    __attribute__((used)) static struct { \
        const void *replacement; \
        const void *replacee; \
    } _interpose_##_replacee \
        __attribute__((section("__DATA,__interpose"))) = { \
            (const void *)(unsigned long)&_replacement, \
            (const void *)(unsigned long)&_replacee \
        };

// Fixed-size open-addressed dedup table (per-process) to avoid flooding NDJSON
// when tools repeatedly query the same env var or open the same file.
#define DEDUP_SLOTS 4096
static uint64_t g_dedup_table[DEDUP_SLOTS];
static os_unfair_lock g_lock = OS_UNFAIR_LOCK_INIT;
static int g_trace_fd = -2; // -2: uninitialized, -1: disabled, >=0: open fd
static char g_trace_out[1024];
static volatile bool g_ready = false;
static pthread_key_t g_trace_key;

// WHY: Avoid C11 _Thread_local in a DYLD_INSERT_LIBRARIES dylib — dyld/libSystem
// calls interposed functions before TLV bootstrap completes, triggering
// _tlv_bootstrap_error (SIGABRT). Using pthread_key_create in our constructor
// emits no TLV section and stays 100% bootstrap-safe.
__attribute__((constructor)) static void rewit_trace_init(void) {
    if (pthread_key_create(&g_trace_key, NULL) == 0) {
        g_ready = true;
    }
}

static inline bool trace_enter(void) {
    if (!g_ready) return false;
    if (pthread_getspecific(g_trace_key) != NULL) return false;
    pthread_setspecific(g_trace_key, (void *)1);
    return true;
}

static inline void trace_leave(void) {
    pthread_setspecific(g_trace_key, NULL);
}

static uint64_t fnv1a_bytes(uint64_t h, const void *data, size_t n) {
    const unsigned char *p = (const unsigned char *)data;
    for (size_t i = 0; i < n; i++) {
        h ^= (uint64_t)p[i];
        h *= 1099511628211ULL;
    }
    return h;
}

static uint64_t fnv1a_str(const char *s) {
    if (!s) return 0;
    return fnv1a_bytes(14695981039346656037ULL, s, strlen(s));
}

static bool dedup_insert(uint64_t key) {
    if (key == 0) key = 1;
    uint32_t idx = (uint32_t)(key & (DEDUP_SLOTS - 1));
    for (uint32_t probe = 0; probe < 16; probe++) {
        uint32_t slot = (idx + probe) & (DEDUP_SLOTS - 1);
        if (g_dedup_table[slot] == key) {
            return false; // already seen
        }
        if (g_dedup_table[slot] == 0) {
            g_dedup_table[slot] = key;
            return true;
        }
    }
    return true; // table probe saturated; allow emit
}

static int ensure_trace_fd_locked(void) {
    if (g_trace_fd != -2) {
        return g_trace_fd;
    }
    const char *out = getenv("REWIT_TRACE_OUT");
    if (!out || out[0] == '\0' || strlen(out) >= sizeof(g_trace_out)) {
        g_trace_fd = -1;
        return -1;
    }
    strlcpy(g_trace_out, out, sizeof(g_trace_out));
    int fd = open(g_trace_out, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0644);
    g_trace_fd = (fd >= 0) ? fd : -1;
    return g_trace_fd;
}

static size_t json_escape(char *dst, size_t cap, const char *src) {
    if (!src || cap == 0) return 0;
    size_t w = 0;
    for (const unsigned char *p = (const unsigned char *)src; *p && w + 6 < cap; p++) {
        unsigned char c = *p;
        if (c == '"' || c == '\\') {
            dst[w++] = '\\';
            dst[w++] = (char)c;
        } else if (c == '\n') {
            dst[w++] = '\\';
            dst[w++] = 'n';
        } else if (c == '\r') {
            dst[w++] = '\\';
            dst[w++] = 'r';
        } else if (c == '\t') {
            dst[w++] = '\\';
            dst[w++] = 't';
        } else if (c < 0x20) {
            int n = snprintf(dst + w, cap - w, "\\u%04x", (unsigned)c);
            if (n > 0) w += (size_t)n;
        } else {
            dst[w++] = (char)c;
        }
    }
    dst[w] = '\0';
    return w;
}

static void emit_line(uint64_t dedup_key, const char *line, size_t len) {
    int saved_errno = errno;
    os_unfair_lock_lock(&g_lock);
    int fd = ensure_trace_fd_locked();
    if (fd >= 0 && dedup_insert(dedup_key)) {
        (void)write(fd, line, len);
    }
    os_unfair_lock_unlock(&g_lock);
    errno = saved_errno;
}

static bool should_skip_path(const char *path, bool is_write) {
    if (!path || path[0] == '\0') return true;
    if (g_trace_out[0] != '\0' && strcmp(path, g_trace_out) == 0) return true;
    if (strncmp(path, "/dev/", 5) == 0) return true;
    if (!is_write) {
        if (strncmp(path, "/System/Library/", 16) == 0) return true;
        if (strncmp(path, "/usr/lib/", 9) == 0) return true;
        if (strncmp(path, "/usr/share/", 11) == 0) return true;
        if (strncmp(path, "/private/var/db/", 16) == 0) return true;
        if (strncmp(path, "/Library/Preferences/", 21) == 0) return true;
    }
    return false;
}

static void record_file(const char *path, int oflag) {
    bool is_write = (oflag & (O_WRONLY | O_RDWR | O_CREAT | O_TRUNC | O_APPEND)) != 0;
    if (should_skip_path(path, is_write)) return;

    char absbuf[1024];
    const char *final_path = path;
    if (path[0] != '/') {
        char cwd[512];
        if (getcwd(cwd, sizeof(cwd)) != NULL) {
            int n = snprintf(absbuf, sizeof(absbuf), "%s/%s", cwd, path);
            if (n > 0 && (size_t)n < sizeof(absbuf)) {
                final_path = absbuf;
            }
        }
    }

    char esc[1200];
    json_escape(esc, sizeof(esc), final_path);

    char line[1400];
    const char *op = is_write ? "w" : "r";
    int n = snprintf(line, sizeof(line), "{\"k\":\"f\",\"op\":\"%s\",\"p\":\"%s\",\"pid\":%d}\n",
                     op, esc, (int)getpid());
    if (n <= 0 || (size_t)n >= sizeof(line)) return;

    uint64_t key = fnv1a_bytes(is_write ? 0x9e3779b97f4a7c15ULL : 0xcbf29ce484222325ULL,
                               final_path, strlen(final_path));
    emit_line(key, line, (size_t)n);
}

static bool should_skip_env(const char *name) {
    if (!name || name[0] == '\0') return true;
    if (strncmp(name, "REWIT_TRACE_", 12) == 0) return true;
    if (strncmp(name, "DYLD_", 5) == 0) return true;
    if (strncmp(name, "Malloc", 6) == 0) return true;
    if (strncmp(name, "__CF_", 5) == 0) return true;
    return false;
}

static void record_env(const char *name, const char *val) {
    if (should_skip_env(name)) return;

    char esc_name[256];
    json_escape(esc_name, sizeof(esc_name), name);

    char line[512];
    int n;
    uint64_t vh = val ? fnv1a_str(val) : 0;
    if (val != NULL) {
        n = snprintf(line, sizeof(line),
                     "{\"k\":\"e\",\"n\":\"%s\",\"ok\":true,\"vh\":\"%016llx\",\"pid\":%d}\n",
                     esc_name, (unsigned long long)vh, (int)getpid());
    } else {
        n = snprintf(line, sizeof(line),
                     "{\"k\":\"e\",\"n\":\"%s\",\"ok\":false,\"pid\":%d}\n",
                     esc_name, (int)getpid());
    }
    if (n <= 0 || (size_t)n >= sizeof(line)) return;

    uint64_t key = fnv1a_bytes(0x517cc1b727220a95ULL ^ vh, name, strlen(name));
    emit_line(key, line, (size_t)n);
}

static void record_spawn(const char *path) {
    if (!path || path[0] == '\0') return;
    char esc[1024];
    json_escape(esc, sizeof(esc), path);

    char line[1200];
    int n = snprintf(line, sizeof(line), "{\"k\":\"s\",\"p\":\"%s\",\"pid\":%d}\n",
                     esc, (int)getpid());
    if (n <= 0 || (size_t)n >= sizeof(line)) return;

    uint64_t key = fnv1a_bytes(0x2545f4914f6cdd1dULL, path, strlen(path));
    emit_line(key, line, (size_t)n);
}

static void record_connect(const struct sockaddr *addr, socklen_t addrlen) {
    if (!addr || addrlen < (socklen_t)sizeof(sa_family_t)) return;
    char target[256];
    target[0] = '\0';

    if (addr->sa_family == AF_INET && addrlen >= (socklen_t)sizeof(struct sockaddr_in)) {
        const struct sockaddr_in *in = (const struct sockaddr_in *)addr;
        char ip[INET_ADDRSTRLEN];
        if (inet_ntop(AF_INET, &in->sin_addr, ip, sizeof(ip))) {
            snprintf(target, sizeof(target), "%s:%u", ip, (unsigned)ntohs(in->sin_port));
        }
    } else if (addr->sa_family == AF_INET6 && addrlen >= (socklen_t)sizeof(struct sockaddr_in6)) {
        const struct sockaddr_in6 *in6 = (const struct sockaddr_in6 *)addr;
        char ip[INET6_ADDRSTRLEN];
        if (inet_ntop(AF_INET6, &in6->sin6_addr, ip, sizeof(ip))) {
            snprintf(target, sizeof(target), "[%s]:%u", ip, (unsigned)ntohs(in6->sin6_port));
        }
    } else if (addr->sa_family == AF_UNIX && addrlen > (socklen_t)sizeof(sa_family_t)) {
        const struct sockaddr_un *un = (const struct sockaddr_un *)addr;
        if (un->sun_path[0] != '\0') {
            snprintf(target, sizeof(target), "unix:%.*s",
                     (int)(sizeof(un->sun_path) - 1), un->sun_path);
        }
    }

    if (target[0] == '\0') return;
    char esc[320];
    json_escape(esc, sizeof(esc), target);

    char line[420];
    int n = snprintf(line, sizeof(line), "{\"k\":\"n\",\"a\":\"%s\",\"pid\":%d}\n",
                     esc, (int)getpid());
    if (n <= 0 || (size_t)n >= sizeof(line)) return;

    uint64_t key = fnv1a_bytes(0x94d049bb133111ebULL, target, strlen(target));
    emit_line(key, line, (size_t)n);
}

// --- Interposed libc functions ---

static int rewit_open(const char *path, int oflag, ...) {
    mode_t mode = 0;
    if (oflag & O_CREAT) {
        va_list ap;
        va_start(ap, oflag);
        mode = (mode_t)va_arg(ap, int);
        va_end(ap);
    }
    int fd = (oflag & O_CREAT) ? open(path, oflag, mode) : open(path, oflag);
    if (fd >= 0 && trace_enter()) {
        record_file(path, oflag);
        trace_leave();
    }
    return fd;
}
DYLD_INTERPOSE(rewit_open, open)

static int rewit_openat(int dirfd, const char *path, int oflag, ...) {
    mode_t mode = 0;
    if (oflag & O_CREAT) {
        va_list ap;
        va_start(ap, oflag);
        mode = (mode_t)va_arg(ap, int);
        va_end(ap);
    }
    int fd = (oflag & O_CREAT) ? openat(dirfd, path, oflag, mode) : openat(dirfd, path, oflag);
    if (fd >= 0 && (dirfd == AT_FDCWD || (path && path[0] == '/')) && trace_enter()) {
        record_file(path, oflag);
        trace_leave();
    }
    return fd;
}
DYLD_INTERPOSE(rewit_openat, openat)

static char *rewit_getenv(const char *name) {
    char *val = getenv(name);
    if (trace_enter()) {
        record_env(name, val);
        trace_leave();
    }
    return val;
}
DYLD_INTERPOSE(rewit_getenv, getenv)

static int rewit_posix_spawn(pid_t *pid, const char *path,
                             const posix_spawn_file_actions_t *file_actions,
                             const posix_spawnattr_t *attrp,
                             char *const argv[], char *const envp[]) {
    if (trace_enter()) {
        record_spawn(path);
        trace_leave();
    }
    return posix_spawn(pid, path, file_actions, attrp, argv, envp);
}
DYLD_INTERPOSE(rewit_posix_spawn, posix_spawn)

static int rewit_posix_spawnp(pid_t *pid, const char *file,
                              const posix_spawn_file_actions_t *file_actions,
                              const posix_spawnattr_t *attrp,
                              char *const argv[], char *const envp[]) {
    if (trace_enter()) {
        record_spawn(file);
        trace_leave();
    }
    return posix_spawnp(pid, file, file_actions, attrp, argv, envp);
}
DYLD_INTERPOSE(rewit_posix_spawnp, posix_spawnp)

static int rewit_execve(const char *path, char *const argv[], char *const envp[]) {
    if (trace_enter()) {
        record_spawn(path);
        trace_leave();
    }
    return execve(path, argv, envp);
}
DYLD_INTERPOSE(rewit_execve, execve)

static int rewit_connect(int sockfd, const struct sockaddr *addr, socklen_t addrlen) {
    if (trace_enter()) {
        record_connect(addr, addrlen);
        trace_leave();
    }
    return connect(sockfd, addr, addrlen);
}
DYLD_INTERPOSE(rewit_connect, connect)
