#define _GNU_SOURCE

#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/types.h>
#include <unistd.h>

void goby_ignore_sigpipe(void) {
    signal(SIGPIPE, SIG_IGN);
}

#define GOBY_MAX_CTRL_FDS 3

int goby_recv_ctrl_header(int sock, uint8_t hdr[4], int *out_fds, int max_fds, int *out_nfds) {
    if (!hdr || !out_nfds) {
        errno = EINVAL;
        return -1;
    }
    *out_nfds = 0;
    if (max_fds < 0 || (max_fds > 0 && !out_fds)) {
        errno = EINVAL;
        return -1;
    }

    int received_fds[GOBY_MAX_CTRL_FDS];
    int nfds = 0;

    union {
        struct cmsghdr hdr;
        unsigned char buf[CMSG_SPACE(sizeof(int) * GOBY_MAX_CTRL_FDS)];
    } cmsg_buf;
    memset(&cmsg_buf, 0, sizeof(cmsg_buf));

    struct iovec iov;
    iov.iov_base = hdr;
    iov.iov_len = 4;

    struct msghdr msg;
    memset(&msg, 0, sizeof(msg));
    msg.msg_iov = &iov;
    msg.msg_iovlen = 1;
    msg.msg_control = cmsg_buf.buf;
    msg.msg_controllen = sizeof(cmsg_buf.buf);

    int flags = 0;
#ifdef MSG_CMSG_CLOEXEC
    flags |= MSG_CMSG_CLOEXEC;
#endif

    ssize_t n;
    for (;;) {
        n = recvmsg(sock, &msg, flags);
        if (n < 0 && errno == EINTR) {
            continue;
        }
        break;
    }

    if (n == 0) {
        /* Clean EOF before any header bytes; close any stray fds if delivered. */
        if (msg.msg_controllen > 0) {
            for (struct cmsghdr *cm = CMSG_FIRSTHDR(&msg); cm != NULL; cm = CMSG_NXTHDR(&msg, cm)) {
                if (cm->cmsg_level == SOL_SOCKET && cm->cmsg_type == SCM_RIGHTS) {
                    size_t data_len = (size_t)cm->cmsg_len > (size_t)CMSG_LEN(0)
                        ? (size_t)cm->cmsg_len - (size_t)CMSG_LEN(0)
                        : 0;
                    size_t count = data_len / sizeof(int);
                    for (size_t i = 0; i < count; i++) {
                        int fd = -1;
                        memcpy(&fd, CMSG_DATA(cm) + i * sizeof(int), sizeof(int));
                        if (fd >= 0) {
                            close(fd);
                        }
                    }
                }
            }
        }
        return 0;
    }
    if (n < 0) {
        return -1;
    }

    int fd_err = 0;
    for (struct cmsghdr *cm = CMSG_FIRSTHDR(&msg); cm != NULL; cm = CMSG_NXTHDR(&msg, cm)) {
        if (cm->cmsg_level == SOL_SOCKET && cm->cmsg_type == SCM_RIGHTS) {
            size_t data_len = (size_t)cm->cmsg_len > (size_t)CMSG_LEN(0)
                ? (size_t)cm->cmsg_len - (size_t)CMSG_LEN(0)
                : 0;
            size_t count = data_len / sizeof(int);
            for (size_t i = 0; i < count; i++) {
                int fd = -1;
                memcpy(&fd, CMSG_DATA(cm) + i * sizeof(int), sizeof(int));
                if (fd < 0) {
                    continue;
                }
                (void)fcntl(fd, F_SETFD, FD_CLOEXEC);
                if (nfds < max_fds && nfds < GOBY_MAX_CTRL_FDS) {
                    received_fds[nfds++] = fd;
                } else {
                    close(fd);
                    fd_err = 1;
                }
            }
        }
    }

    if ((msg.msg_flags & (MSG_CTRUNC | MSG_TRUNC)) != 0 || fd_err) {
        for (int i = 0; i < nfds; i++) {
            close(received_fds[i]);
        }
        errno = EMSGSIZE;
        return -1;
    }

    size_t got = (size_t)n;
    while (got < 4) {
        ssize_t r = read(sock, hdr + got, 4 - got);
        if (r < 0) {
            if (errno == EINTR) {
                continue;
            }
            for (int i = 0; i < nfds; i++) {
                close(received_fds[i]);
            }
            return -1;
        }
        if (r == 0) {
            for (int i = 0; i < nfds; i++) {
                close(received_fds[i]);
            }
            errno = EPIPE;
            return -1;
        }
        got += (size_t)r;
    }

    for (int i = 0; i < nfds; i++) {
        out_fds[i] = received_fds[i];
    }
    *out_nfds = nfds;
    return 1;
}
