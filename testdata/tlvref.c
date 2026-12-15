/* Reference for alsatlv_test.go: runs alsa-lib's own TLV functions (and
 * bluealsa-aplay 4.3.1's volume formulas) over the TLVs below and prints
 * testdata/tlv_golden.txt. Regenerate with:
 *	cc -O2 -o /tmp/tlvref testdata/tlvref.c -lasound -lm && /tmp/tlvref | gzip -9n > testdata/tlv_golden.txt.gz
 */
#include <alsa/asoundlib.h>
#include <math.h>
#include <stdio.h>

#define MUTE_STEP(step, mute) ((step) | ((mute) ? 0x10000 : 0))

struct tc {
	const char *name;
	long rmin, rmax;
	unsigned int n;
	unsigned int tlv[40];
};

static struct tc cases[] = {
	/* the Pi's USB card: 'Speaker Playback Volume', 0..45, dBminmax -45..0 */
	{ "speaker", 0, 45, 4, { 4, 8, (unsigned)-4500, 0 } },
	/* softvol 'SoftMaster' as /etc/asound.conf creates it: 0..255, -51 dB, 0.2 dB steps */
	{ "softmaster", 0, 255, 4, { 1, 8, (unsigned)-5100, MUTE_STEP(20, 0) } },
	{ "scale_mute", 0, 100, 4, { 1, 8, (unsigned)-6000, MUTE_STEP(60, 1) } },
	{ "scale_pos", 0, 31, 4, { 1, 8, (unsigned)-3450, MUTE_STEP(150, 0) } },
	{ "scale_step0", 0, 10, 4, { 1, 8, (unsigned)-1000, MUTE_STEP(0, 1) } },
	{ "minmax_mute", 0, 31, 4, { 5, 8, (unsigned)-5000, 600 } },
	{ "minmax_off", 10, 73, 4, { 4, 8, (unsigned)-3000, (unsigned)-700 } },
	{ "minmax_flat", 5, 5, 4, { 4, 8, (unsigned)-3000, 0 } },
	{ "linear", 0, 255, 4, { 2, 8, (unsigned)-6000, 0 } },
	{ "linear_mute", 0, 100, 4, { 2, 8, (unsigned)-9999999, 0 } },
	{ "linear_gain", 3, 200, 4, { 2, 8, (unsigned)-3000, 1200 } },
	/* HDA-style range: 0..15 at 2 dB with mute, 16..63 at 0.5 dB */
	{ "range", 0, 63, 14, { 3, 48,
		0, 15, 1, 8, (unsigned)-6000, MUTE_STEP(200, 1),
		16, 63, 1, 8, (unsigned)-2800, MUTE_STEP(50, 0) } },
	/* a range whose last item reaches past the control's max, with a gap in dB */
	{ "range_clip", 0, 30, 14, { 3, 48,
		0, 10, 4, 8, (unsigned)-4000, (unsigned)-2000,
		11, 40, 2, 8, (unsigned)-1500, 600 } },
	/* a container holding something else first, then the dB scale */
	{ "container", 0, 45, 10, { 0, 32, 0x101, 8, 3, 4, 4, 8, (unsigned)-4500, 0 } },
};

int main(void) {
	for (size_t c = 0; c < sizeof(cases) / sizeof(cases[0]); c++) {
		struct tc *t = &cases[c];
		unsigned int buf[1024] = {0};
		memcpy(buf, t->tlv, t->n * sizeof(int));
		unsigned int *db;
		int sz = snd_tlv_parse_dB_info(buf, sizeof(buf), &db);
		printf("case %s %ld %ld", t->name, t->rmin, t->rmax);
		for (unsigned i = 0; i < t->n; i++)
			printf(" %d", (int)t->tlv[i]);
		printf("\nparse %d %d\n", sz, sz > 0 ? (int)(db - buf) : -1);
		if (sz < 0)
			continue;
		long mn = 0, mx = 0;
		int err = snd_tlv_get_dB_range(db, t->rmin, t->rmax, &mn, &mx);
		printf("range %d %ld %ld\n", err, mn, mx);
		for (long r = t->rmin - 1; r <= t->rmax + 1; r++) {
			long g = 0;
			err = snd_tlv_convert_to_dB(db, t->rmin, t->rmax, r, &g);
			printf("todb %ld %d %ld\n", r, err, g);
		}
		long lo = (mn < -20000 ? -20000 : mn) - 150, hi = mx + 150;
		long special[] = { -9999999, -9999998, -2147483647L - 1, mn, mx, mn + 1, mx - 1 };
		for (int dir = -1; dir <= 1; dir++) {
			for (long g = lo; g <= hi; g += 13) {
				long v = 0;
				err = snd_tlv_convert_from_dB(db, t->rmin, t->rmax, g, &v, dir);
				printf("fromdb %ld %d %d %ld\n", g, dir, err, v);
			}
			for (size_t i = 0; i < sizeof(special) / sizeof(special[0]); i++) {
				long v = 0;
				err = snd_tlv_convert_from_dB(db, t->rmin, t->rmax, special[i], &v, dir);
				printf("fromdb %ld %d %d %ld\n", special[i], dir, err, v);
			}
		}
		/* bluealsa-aplay: io_worker_mixer_volume_sync_snd_mixer_elem (BT -> card) */
		for (int v = 1; v <= 127; v++) {
			long g = 10 * log2(1.0 * v / 127) * 100;
			g += mx;
			long raw = 0;
			err = snd_tlv_convert_from_dB(db, t->rmin, t->rmax, g, &raw, 0);
			printf("bt2raw %d %ld %d %ld\n", v, g, err, raw);
		}
		/* io_worker_mixer_volume_sync_ba_pcm (card -> BT), both channels at raw */
		for (long r = t->rmin; r <= t->rmax; r++) {
			long g = 0;
			if (snd_tlv_convert_to_dB(db, t->rmin, t->rmax, r, &g) < 0)
				continue;
			long long sum = 0;
			for (int ch = 0; ch < 2; ch++)
				sum += g - mx;
			int v = lround(pow(2, (0.01 * sum / 2) / 10) * 127);
			printf("raw2bt %ld %d\n", r, v);
		}
	}
	return 0;
}
