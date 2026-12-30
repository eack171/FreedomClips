// Recognises laughing and yelling. A small, dependency-free runner for Google's YAMNet sound model.
//   rx_score(48 kHz mono samples, RX_SAMPLES of them, out) -> out[0] laughing, out[1] yelling, out[2] talking (each 0..1)
#include <math.h>
#include <stdlib.h>
#include <string.h>
#ifdef _WIN32
#define API __declspec(dllexport)
#else
#define API
#endif
#define RX_SAMPLES 46944 // 0.978 s
enum { FRAMES = 96, BANDS = 64, FFT = 512, WIN = 400, HOP = 160, N16 = WIN + HOP * (FRAMES - 1), TAPS = 63, CLASSES = 521 };
extern const unsigned char rx_weights[]; // from weights.bin
__asm__(
#ifdef _WIN32
".section .rdata,\"dr\"\n"
#else
".section .rodata\n"
#endif
".globl rx_weights\n.balign 16\nrx_weights:\n.incbin \"weights.bin\"\n.text\n"
#ifndef _WIN32
".section .note.GNU-stack,\"\",@progbits\n.text\n"
#endif
);
static const struct { short stride, in, out; } L[14] = {{2,1,32},{1,32,64},{2,64,128},{1,128,128},{2,128,256},{1,256,256},{2,256,512},{1,512,512},{1,512,512},{1,512,512},{1,512,512},{1,512,512},{2,512,1024},{1,1024,1024}};
static float *W, fir[TAPS], win[WIN], mel[BANDS][FFT / 2 + 1], cs[FFT / 2], sn[FFT / 2];

static float half(unsigned short h) { unsigned s = (h & 0x8000u) << 16, e = h >> 10 & 31, m = h & 1023; float f; if (!e) { f = m / 16777216.f; return s ? -f : f; } unsigned b = s | (e + 112) << 23 | m << 13; memcpy(&f, &b, 4); return f; }

API int rx_init(void) {
    if (W) return 1;
    size_t n = 9 * 32 + 32; for (int i = 1; i < 14; i++) n += 10 * (size_t)L[i].in + ((size_t)L[i].in + 1) * L[i].out; n += 1025 * CLASSES;
    float *w = malloc(n * 4); if (!w) return 0;
    const unsigned short *h = (const unsigned short *)rx_weights; for (size_t i = 0; i < n; i++) w[i] = half(h[i]);
    double sum = 0; for (int i = 0; i < TAPS; i++) { double x = i - TAPS / 2, c = 7600. / 48000, v = (x ? sin(2 * M_PI * c * x) / (M_PI * x) : 2 * c) * (0.42 - 0.5 * cos(2 * M_PI * i / (TAPS - 1)) + 0.08 * cos(4 * M_PI * i / (TAPS - 1))); fir[i] = v; sum += v; }
    for (int i = 0; i < TAPS; i++) fir[i] /= sum;
    for (int i = 0; i < WIN; i++) win[i] = 0.5 - 0.5 * cos(2 * M_PI * i / WIN);
    for (int i = 0; i < FFT / 2; i++) { cs[i] = cos(2 * M_PI * i / FFT); sn[i] = -sin(2 * M_PI * i / FFT); }
#define HZ(f) (1127 * log(1 + (f) / 700.))
    double lo = HZ(125), st = (HZ(7500) - lo) / (BANDS + 1);
    for (int b = 0; b < BANDS; b++) for (int k = 1; k <= FFT / 2; k++) { double m = HZ(k * 16000. / FFT), a = (m - lo - b * st) / st, z = (lo + (b + 2) * st - m) / st, v = a < z ? a : z; mel[b][k] = v > 0 ? v : 0; }
    W = w; return 1;
}

static void fft(float *re, float *im) {
    for (int i = 1, j = 0; i < FFT; i++) { int b = FFT >> 1; for (; j & b; b >>= 1) j ^= b; j ^= b; if (i < j) { float t = re[i]; re[i] = re[j]; re[j] = t; } } // input is real
    for (int n = 2; n <= FFT; n <<= 1) for (int i = 0; i < FFT; i += n) for (int k = 0; k < n / 2; k++) {
        float c = cs[k * (FFT / n)], s = sn[k * (FFT / n)], *a = re + i + k, *b = im + i + k, x = a[n / 2] * c - b[n / 2] * s, y = a[n / 2] * s + b[n / 2] * c;
        a[n / 2] = *a - x; b[n / 2] = *b - y; *a += x; *b += y; }
}

// 3x3 convolution, height x width x channels, padded the way TensorFlow does it
static void conv3(const float *x, int h, int w, int in, int out, int st, const float *k, const float *b, float *y, int *oh, int *ow) {
    *oh = (h + st - 1) / st; *ow = (w + st - 1) / st;
    int pt = ((*oh - 1) * st + 3 - h) / 2, pl = ((*ow - 1) * st + 3 - w) / 2;
    for (int r = 0; r < *oh; r++) for (int c = 0; c < *ow; c++, y += out) {
        memcpy(y, b, out * 4);
        for (int i = 0; i < 3; i++) for (int j = 0; j < 3; j++) {
            int rr = r * st - pt + i, cc = c * st - pl + j; if (rr < 0 || cc < 0 || rr >= h || cc >= w) continue;
            const float *p = x + (rr * w + cc) * in, *q = k + (i * 3 + j) * out;
            if (in == 1) { float v = *p; for (int o = 0; o < out; o++) y[o] += v * q[o]; } else for (int o = 0; o < out; o++) y[o] += p[o] * q[o];
        }
        for (int o = 0; o < out; o++) y[o] = y[o] > 0 ? y[o] : 0;
    }
}

API int rx_score(const float *x, int n, float *out) {
    if (n < RX_SAMPLES || !rx_init()) return 0;
    float *m = malloc((N16 + 48 * 32 * 64 * 2 + 4096) * 4); if (!m) return 0;
    float *s = m, *a = m + N16, *b = a + 48 * 32 * 64;
    for (int i = 0; i < N16; i++) { float v = 0; for (int k = 0; k < TAPS; k++) { int p = i * 3 + k; if (p < n) v += fir[k] * x[p]; } s[i] = v; }
    for (int f = 0; f < FRAMES; f++) {
        float re[FFT] = {0}, im[FFT] = {0}; for (int i = 0; i < WIN; i++) re[i] = s[f * HOP + i] * win[i];
        fft(re, im); for (int k = 0; k <= FFT / 2; k++) re[k] = sqrtf(re[k] * re[k] + im[k] * im[k]);
        for (int d = 0; d < BANDS; d++) { float v = 0; for (int k = 1; k <= FFT / 2; k++) v += re[k] * mel[d][k]; a[f * BANDS + d] = logf(v + 0.001f); }
    }
    int h = FRAMES, w = BANDS; const float *p = W;
    conv3(a, h, w, 1, 32, 2, p, p + 288, b, &h, &w); p += 320;
    for (int i = 1; i < 14; i++) {
        int in = L[i].in, on = L[i].out; conv3(b, h, w, in, in, L[i].stride, p, p + 9 * in, a, &h, &w); p += 10 * in;
        const float *bias = p + (size_t)in * on;
        for (int c = 0; c < h * w; c++) { float *y = b + c * on; memcpy(y, bias, on * 4); for (int k = 0; k < in; k++) { float v = a[c * in + k]; if (v == 0) continue; const float *q = p + (size_t)k * on; for (int o = 0; o < on; o++) y[o] += v * q[o]; } for (int o = 0; o < on; o++) y[o] = y[o] > 0 ? y[o] : 0; }
        p = bias + on;
    }
    float avg[1024] = {0}, cl[CLASSES]; for (int c = 0; c < h * w; c++) for (int k = 0; k < 1024; k++) avg[k] += b[c * 1024 + k]; memcpy(cl, p + 1024 * CLASSES, sizeof cl);
    for (int k = 0; k < 1024; k++) { float v = avg[k] / (h * w); for (int o = 0; o < CLASSES; o++) cl[o] += v * p[(size_t)k * CLASSES + o]; }
    free(m);
    for (int o = 0; o < CLASSES; o++) cl[o] = 1 / (1 + expf(-cl[o]));
    out[0] = out[1] = 0; for (int o = 13; o <= 18; o++) if (o != 14 && cl[o] > out[0]) out[0] = cl[o]; // 14 is babies 
    for (int o = 6; o <= 11; o++) if (cl[o] > out[1]) out[1] = cl[o];
    out[2] = cl[0];
#ifdef RX_ALL
    memcpy(out + 3, cl, sizeof cl);
#endif
    return 1;
}
