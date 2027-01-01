#include "mili_ffi.h"
#include <stdint.h>
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

struct MiliEngine {
    uint32_t threads;
};

struct MiliCancel {
    volatile int flag;
};

#ifdef BAD_ABI
uint32_t mili_abi_version(void) { return 2; }
#else
uint32_t mili_abi_version(void) { return 1; }
#endif

static void set_err(char *buf, size_t cap, const char *msg) {
    if (!buf || cap == 0) return;
    size_t n = strlen(msg);
    if (n >= cap) n = cap - 1;
    memcpy(buf, msg, n);
    buf[n] = 0;
}

static void put_u16(uint8_t *p, uint16_t v) {
    p[0] = (uint8_t)(v & 0xff);
    p[1] = (uint8_t)(v >> 8);
}

static void put_u32(uint8_t *p, uint32_t v) {
    p[0] = (uint8_t)(v & 0xff);
    p[1] = (uint8_t)((v >> 8) & 0xff);
    p[2] = (uint8_t)((v >> 16) & 0xff);
    p[3] = (uint8_t)((v >> 24) & 0xff);
}

static void sleep_ms(int ms) {
    struct timespec ts;
    ts.tv_sec = ms / 1000;
    ts.tv_nsec = (long)(ms % 1000) * 1000000L;
    nanosleep(&ts, NULL);
}

struct MiliEngine *mili_create(const char *models_dir,
                               const char *user_dict_zh,
                               const char *user_dict_en,
                               uint32_t threads,
                               char *err_buf, size_t err_cap) {
    (void)user_dict_zh;
    (void)user_dict_en;
    if (!models_dir || !*models_dir) {
        set_err(err_buf, err_cap, "models_dir must not be empty");
        return NULL;
    }
    if (strstr(models_dir, "missing") != NULL) {
        set_err(err_buf, err_cap, "model directory missing");
        return NULL;
    }
    if (threads == 0 || threads > 64) {
        set_err(err_buf, err_cap, "threads must be 1..64");
        return NULL;
    }
    struct MiliEngine *e = (struct MiliEngine *)calloc(1, sizeof(*e));
    if (!e) {
        set_err(err_buf, err_cap, "out of memory");
        return NULL;
    }
    e->threads = threads;
    return e;
}

void mili_destroy(struct MiliEngine *engine) {
    free(engine);
}

int32_t mili_voices(struct MiliEngine *engine, char *out_buf, size_t out_cap) {
    if (!engine) return -1;
    const char *csv = "suqing,linxi,luchuan";
    size_t needed = strlen(csv) + 1;
    if (out_buf && out_cap >= needed) {
        memcpy(out_buf, csv, needed);
    }
    return (int32_t)needed;
}

struct MiliCancel *mili_cancel_new(void) {
    struct MiliCancel *c = (struct MiliCancel *)calloc(1, sizeof(*c));
    return c;
}

void mili_cancel_request(struct MiliCancel *cancel) {
    if (cancel) cancel->flag = 1;
}

void mili_cancel_free(struct MiliCancel *cancel) {
    free(cancel);
}

typedef struct {
    uint64_t magic;
    size_t len;
} BufHeader;

#define BUF_MAGIC 0x4d494c4942554631ULL

void mili_free_buffer(uint8_t *buf, size_t len) {
    if (!buf) return;
    BufHeader *h = (BufHeader *)(buf - sizeof(BufHeader));
    if (h->magic != BUF_MAGIC || h->len != len) {
        abort();
    }
    h->magic = 0;
    free(h);
}

static int contains(const uint8_t *text, size_t len, const char *needle) {
    size_t n = strlen(needle);
    if (n == 0 || len < n) return 0;
    for (size_t i = 0; i + n <= len; i++) {
        if (memcmp(text + i, needle, n) == 0) return 1;
    }
    return 0;
}

int32_t mili_synthesize(struct MiliEngine *engine,
                        const uint8_t *text_ptr, size_t text_len,
                        const char *voice_utf8,
                        float speed, float pitch_shift, uint32_t seed,
                        struct MiliCancel *cancel,
                        uint8_t **out_buf, size_t *out_len,
                        char *err_buf, size_t err_cap) {
    if (out_buf) *out_buf = NULL;
    if (out_len) *out_len = 0;
    if (!engine || !text_ptr || text_len == 0 || !voice_utf8 || !out_buf || !out_len || !cancel) {
        set_err(err_buf, err_cap, "invalid argument");
        return 1;
    }
    if (strcmp(voice_utf8, "unknown") == 0) {
        set_err(err_buf, err_cap, "unknown voice");
        return 1;
    }
    if (cancel->flag) {
        set_err(err_buf, err_cap, "cancelled");
        return 5;
    }
    if (contains(text_ptr, text_len, "FAIL")) {
        set_err(err_buf, err_cap, "synth failure");
        return 3;
    }
    if (contains(text_ptr, text_len, "PANIC")) {
        set_err(err_buf, err_cap, "panic");
        return 4;
    }
    if (contains(text_ptr, text_len, "WAIT")) {
        for (int i = 0; i < 200; i++) {
            if (cancel->flag) {
                set_err(err_buf, err_cap, "cancelled");
                return 5;
            }
            sleep_ms(5);
        }
        set_err(err_buf, err_cap, "timeout");
        return 1;
    }
    if (contains(text_ptr, text_len, "SLOWCLOSE")) {
        sleep_ms(150);
    }
    size_t data_len = 8; /* 4 PCM16 samples */
    size_t total = 44 + data_len;
    BufHeader *header = (BufHeader *)calloc(1, sizeof(BufHeader) + total);
    if (!header) {
        set_err(err_buf, err_cap, "out of memory");
        return 3;
    }
    header->magic = BUF_MAGIC;
    header->len = total;
    uint8_t *wav = (uint8_t *)(header + 1);
    memcpy(wav, "RIFF", 4);
    put_u32(wav + 4, 36 + (uint32_t)data_len);
    memcpy(wav + 8, "WAVE", 4);
    memcpy(wav + 12, "fmt ", 4);
    put_u32(wav + 16, 16);
    put_u16(wav + 20, 1);
    put_u16(wav + 22, 1);
    put_u32(wav + 24, 24000);
    put_u32(wav + 28, 48000);
    put_u16(wav + 32, 2);
    put_u16(wav + 34, 16);
    memcpy(wav + 36, "data", 4);
    put_u32(wav + 40, (uint32_t)data_len);
    /* Encode ABI inputs into four PCM16 samples so Go tests can verify argument order. */
    put_u16(wav + 44, (uint16_t)(int16_t)(speed * 100.0f));
    put_u16(wav + 46, (uint16_t)(int16_t)(pitch_shift * 100.0f));
    put_u16(wav + 48, (uint16_t)(int16_t)seed);
    put_u16(wav + 50, (uint16_t)(int16_t)text_len);
    *out_buf = wav;
    *out_len = total;
    return 0;
}
