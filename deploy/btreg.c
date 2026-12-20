/*
 * btreg: the Bluetooth latency regulator's sampling loop, for one stream.
 *
 *   btreg <path> <id> [rate]
 *
 * A line-for-line port of regulate() in btlatency.go (read the comments there): same
 * constants, same 50 ms tick, same floor/pending/discard logic, same log lines. It exists
 * because on the Zero W every clock read is a system call (no vDSO), and Go's runtime makes
 * ~20 of them per tick plus several thread wakeups; this makes 2 (read the timer, FIONREAD).
 * speakerd bt-agent starts one per stream and falls back to its own loop without it.
 *
 * path: /proc/<bluealsa-aplay>/fd/<n>; id: what that link pointed to ("pipe:[ino]"); rate:
 * the stream's sample rate (the floor is 20 ms at that rate; 960 frames if unknown).
 * Exits when the link points elsewhere. Build: cc -O2 -o btreg btreg.c
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/timerfd.h>
#include <unistd.h>

/* Fresh mode (see btlatency.go: btFresh); 0 builds exactly the steady-state loop. */
#ifndef BTREG_FRESH
#define BTREG_FRESH 1
#endif

enum {
	btPipeBytes   = 32768, /* capacity: 186 ms at 44.1 kHz S16 stereo */
	btFloorFrames = 1920,  /* floor to keep when the rate is unknown (~40 ms) */
	btTickMs      = 50,
	btWindow      = 200, /* ticks per floor measurement (10 s) */
	btStepFrames  = 10,  /* most frames discarded per tick (200 frames/s) */
	btFreshWindow = 40,   /* first window after attach or a pause (2 s) */
	btFreshMargin = 1800, /* ...which keeps this much more (~40 ms) */
	btIdleTicks   = 10,   /* empty for this long (500 ms): the sender paused */
	btFastPending = 2000, /* above this backlog, cut... */
	btFastStep    = 20,   /* ...this many frames per tick */
};

static char buf[64 * 1024];

static int queued_frames(int fd) {
	int n;
	if (ioctl(fd, FIONREAD, &n) < 0)
		return -1;
	return n / 4;
}

/* Reads whole S16 stereo frames off the head of the pipe (keeps the stream aligned). */
static int discard(int fd, int frames) {
	if (frames > (int)sizeof(buf) / 4)
		frames = sizeof(buf) / 4;
	ssize_t n = read(fd, buf, (size_t)frames * 4);
	return n < 0 ? 0 : (int)(n / 4);
}

static int min(int a, int b) { return a < b ? a : b; }

/* The floor: 20 ms at the stream's rate (960 frames at 48 kHz, 882 at 44.1 kHz). */
static int floor_frames(int rate) {
	return rate >= 8000 && rate <= 192000 ? rate * 40 / 1000 : btFloorFrames;
}

static int same_pipe(const char *path, const char *id) {
	char cur[256];
	ssize_t n = readlink(path, cur, sizeof(cur) - 1);
	if (n < 0)
		return 0;
	cur[n] = 0;
	return strcmp(cur, id) == 0;
}

int main(int argc, char **argv) {
	if (argc < 3) {
		fprintf(stderr, "usage: btreg <path> <id> [rate]\n");
		return 2;
	}
	const char *path = argv[1], *id = argv[2];
	const int target = floor_frames(argc > 3 ? atoi(argv[3]) : 0);
	setvbuf(stderr, NULL, _IONBF, 0);

	int fd = open(path, O_RDONLY | O_NONBLOCK | O_CLOEXEC);
	if (fd < 0)
		return 0; /* already gone */
	int size = fcntl(fd, F_GETPIPE_SZ);
	if (size >= 0 && size != btPipeBytes) {
		/* A pipe cannot shrink below what it holds: cut an oversized backlog first. */
		int q = queued_frames(fd);
		if (q * 4 > btPipeBytes)
			discard(fd, q - btPipeBytes / 8);
		if (fcntl(fd, F_SETPIPE_SZ, btPipeBytes) < 0)
			fprintf(stderr, "bt latency: %s: set size: %m\n", id);
	}
	fprintf(stderr, "bt latency: regulating stream %s\n", id);

	/* Like Go's time.Ticker: missed ticks are dropped, each wake counts as one. */
	int tfd = timerfd_create(CLOCK_MONOTONIC, TFD_CLOEXEC);
	struct itimerspec its = {{0, btTickMs * 1000000L}, {0, btTickMs * 1000000L}};
	if (tfd < 0 || timerfd_settime(tfd, 0, &its, NULL) < 0) {
		fprintf(stderr, "bt latency: %s: timer: %m\n", id);
		return 1;
	}

	int floor = 1 << 30, pending = 0, dropped = 0, ticks = 0;
	int win = 0, idle = 0, fresh = BTREG_FRESH; /* ticks into this window; empty ticks */
	for (;;) {
		uint64_t expirations;
		if (read(tfd, &expirations, sizeof(expirations)) < 0) {
			if (errno == EINTR)
				continue;
			break;
		}
		ticks++;
		if (ticks % 20 == 0 && !same_pipe(path, id)) /* still bluealsa-aplay's pipe? */
			break;
		int q = queued_frames(fd);
		if (q < 0)
			break;
		int step = BTREG_FRESH && pending > btFastPending ? btFastStep : btStepFrames;
		if (pending > 0 && q > target / 2) {
			int n = discard(fd, min(min(pending, step), q));
			pending -= n;
			dropped += n;
			q -= n;
		}
		floor = min(floor, q);
		win++;
		idle = q > 0 ? 0 : idle + 1;
		if (BTREG_FRESH && idle >= btIdleTicks) { /* paused: measure afresh on resume */
			fresh = 1;
			win = 0;
			floor = 1 << 30;
			pending = 0;
		}
		if (fresh && win == btFreshWindow) {
			if (floor > target + btFreshMargin)
				pending = floor - (target + btFreshMargin);
			fresh = 0;
			win = 0;
			floor = 1 << 30;
		} else if (win == btWindow) {
			if (floor > target)
				pending = floor - target;
			win = 0;
			floor = 1 << 30;
		}
		if (ticks % (btWindow * 6) == 0 && dropped > 0) { /* once a minute */
			fprintf(stderr, "bt latency: trimmed %d frames of backlog in the last minute\n", dropped);
			dropped = 0;
		}
	}
	fprintf(stderr, "bt latency: stream %s ended\n", id);
	return 0;
}
