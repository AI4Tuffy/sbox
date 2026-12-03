#include <errno.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

int main(int argc, char **argv) {
    if (argc < 2) return 2;
    if (strcmp(argv[1], "large") == 0) {
        for (int i = 0; i < 130000; i++) {
            if (fputc('a' + i % 26, stdout) == EOF) return 1;
        }
        return 7;
    }
    if (strcmp(argv[1], "descendant") == 0) {
        pid_t child = fork();
        if (child < 0) return 1;
        if (child == 0) {
            printf("descendant=%ld\n", (long)getpid());
            if (setsid() != -1 || errno != EPERM || setpgid(0, 0) != -1 || errno != EPERM) return 2;
            puts("group changes denied");
            fflush(stdout);
            for (;;) pause();
        }
        int status;
        if (waitpid(child, &status, 0) < 0) return 1;
        return WEXITSTATUS(status);
    }
    if (strcmp(argv[1], "-i") == 0) {
        puts("isolated PTY");
        fflush(stdout);
        char line[128];
        if (fgets(line, sizeof(line), stdin) == NULL) return 1;
        printf("received %s", line);
        return 0;
    }
    printf("%s\n", argv[1]);
    return 0;
}
