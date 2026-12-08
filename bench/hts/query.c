// Run 4 KiB queries against a single open HTSlib BGZF reader and .gzi.
#define _POSIX_C_SOURCE 200809L
#include <inttypes.h>
#include <stdio.h>
#include <time.h>
#include <htslib/bgzf.h>
#include <htslib/hts.h>

static int64_t nanoseconds(void) {
    struct timespec t;
    if (clock_gettime(CLOCK_MONOTONIC, &t) != 0) return -1;
    return (int64_t)t.tv_sec * 1000000000 + t.tv_nsec;
}

int main(int argc, char **argv) {
    if (argc == 1) {
        puts(hts_version());
        return 0;
    }
    if (argc != 3) return 2;
    BGZF *r = bgzf_open(argv[1], "r");
    if (!r || bgzf_index_load(r, argv[1], ".gzi") != 0) return 1;
    FILE *timings = fopen(argv[2], "w");
    if (!timings) return 1;
    uint8_t data[4096];
    int64_t offset;
    int matched;
    while ((matched = scanf("%" SCNd64, &offset)) == 1) {
        int64_t start = nanoseconds();
        if (bgzf_useek(r, offset, SEEK_SET) < 0 ||
            bgzf_read(r, data, sizeof(data)) != sizeof(data)) return 1;
        int64_t end = nanoseconds();
        if (start < 0 || end < start || fprintf(timings, "%" PRId64 "\n", end-start) < 0 ||
            fwrite(data, 1, sizeof(data), stdout) != sizeof(data)) return 1;
    }
    return matched != EOF || ferror(stdin) || fflush(stdout) != 0 ||
           fclose(timings) != 0 || bgzf_close(r) != 0;
}
