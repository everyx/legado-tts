#ifndef MILI_FFI_H
#define MILI_FFI_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define MILI_ABI_VERSION 1u

#define MILI_OK 0
#define MILI_ERR_INVALID 1
#define MILI_ERR_MODEL 2
#define MILI_ERR_SYNTH 3
#define MILI_ERR_PANIC 4
#define MILI_ERR_CANCELLED 5

typedef struct MiliEngine MiliEngine;
typedef struct MiliCancel MiliCancel;

uint32_t mili_abi_version(void);

/*
 * Loads models from models_dir:
 *   trunk.gguf, yomi.gguf, suqing.film.gguf, linxi.film.gguf, luchuan.film.gguf
 * user_dict_zh / user_dict_en may be NULL or empty.
 * Returns NULL on failure; err_buf receives a NUL-terminated UTF-8 message when err_cap > 0.
 */
MiliEngine* mili_create(const char* models_dir,
                        const char* user_dict_zh,
                        const char* user_dict_en,
                        uint32_t threads,
                        char* err_buf, size_t err_cap);

void mili_destroy(MiliEngine* engine);

/*
 * Returns required buffer size in bytes including the trailing NUL (positive), or a negative
 * MILI_ERR_* code on error. Writes a NUL-terminated CSV such as "suqing,linxi,luchuan" when
 * out_buf is non-NULL and out_cap is large enough.
 */
int32_t mili_voices(MiliEngine* engine, char* out_buf, size_t out_cap);

/*
 * Explicit (user) speed must be finite and in [0.25, 4.0]; per-sentence effective speed is
 * clamp(user_speed * calibrated_default_speed, 0.25, 4.0). Writes a canonical 44-byte-header
 * 24 kHz mono PCM16 RIFF/WAVE buffer on success.
 *
 * On success: *out_buf is allocated and must be released with mili_free_buffer(*out_buf, *out_len).
 * On failure: *out_buf is NULL, *out_len is 0, and the caller must not free them.
 * The err_buf receives a NUL-terminated UTF-8 message when err_cap > 0.
 */
int32_t mili_synthesize(MiliEngine* engine,
                        const uint8_t* text_ptr, size_t text_len,
                        const char* voice_utf8,
                        float speed, float pitch_shift, uint32_t seed,
                        MiliCancel* cancel,
                        uint8_t** out_buf, size_t* out_len,
                        char* err_buf, size_t err_cap);

MiliCancel* mili_cancel_new(void);
void mili_cancel_request(MiliCancel* cancel);
void mili_cancel_free(MiliCancel* cancel);

void mili_free_buffer(uint8_t* buf, size_t len);

#ifdef __cplusplus
}
#endif

#endif /* MILI_FFI_H */
