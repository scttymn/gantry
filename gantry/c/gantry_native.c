#define _GNU_SOURCE
#include <stdint.h>
#include <stddef.h>
#include <stdlib.h>
#include <stdio.h>
#include <string.h>
#include <malloc.h>
#include <pthread.h>
#include <errno.h>
#include <unistd.h>
#include <dlfcn.h>
#include <time.h>
#include <sys/socket.h>
#include <netinet/in.h>
#include <arpa/inet.h>
#include <netdb.h>

#include <sodium.h>
#include <openssl/evp.h>
#include <crypt.h>
#include <avif/avif.h>
#if defined(__has_include) && __has_include(<libheif/heif.h>)
#include <libheif/heif.h>
#else
struct heif_context;
struct heif_image_handle;
struct heif_image;
struct heif_reading_options;
struct heif_decoding_options;
enum heif_error_code { heif_error_Ok = 0 };
enum heif_colorspace { heif_colorspace_RGB = 1 };
enum heif_chroma { heif_chroma_interleaved_RGBA = 11 };
enum heif_channel { heif_channel_interleaved = 10 };
struct heif_error {
    int code;
    int subcode;
    const char *message;
};
#endif
#include <curl/curl.h>

static pthread_once_t g_init_once = PTHREAD_ONCE_INIT;
static int g_init_ok = 0;
static pthread_mutex_t g_argon2_mu = PTHREAD_MUTEX_INITIALIZER;

static void do_init(void) {
    if (sodium_init() < 0) {
        g_init_ok = 0;
        return;
    }
    if (curl_global_init(CURL_GLOBAL_DEFAULT) != CURLE_OK) {
        g_init_ok = 0;
        return;
    }
    g_init_ok = 1;
}

static int ensure_init(void) {
    pthread_once(&g_init_once, do_init);
    return g_init_ok;
}

static const uint8_t EMPTY_BYTE = 0;

/* -------------------------------------------------------------------------- */
/* Audited Crypto (libsodium + OpenSSL libcrypto + libxcrypt)                 */
/* -------------------------------------------------------------------------- */

int32_t gantry_native_sha256(
    const uint8_t *data, size_t data_len,
    uint8_t *out, size_t out_len
) {
    if (!ensure_init() || !out || out_len < crypto_hash_sha256_BYTES) {
        return -1;
    }
    const uint8_t *src = (data && data_len > 0) ? data : &EMPTY_BYTE;
    if (crypto_hash_sha256(out, src, (unsigned long long)data_len) != 0) {
        return -1;
    }
    return 0;
}

int32_t gantry_native_hmac_sha256(
    const uint8_t *key, size_t key_len,
    const uint8_t *data, size_t data_len,
    uint8_t *out, size_t out_len
) {
    if (!ensure_init() || !out || out_len < crypto_auth_hmacsha256_BYTES) {
        return -1;
    }
    const uint8_t *k = (key && key_len > 0) ? key : &EMPTY_BYTE;
    const uint8_t *d = (data && data_len > 0) ? data : &EMPTY_BYTE;
    crypto_auth_hmacsha256_state st;
    crypto_auth_hmacsha256_init(&st, k, key_len);
    crypto_auth_hmacsha256_update(&st, d, (unsigned long long)data_len);
    crypto_auth_hmacsha256_final(&st, out);
    sodium_memzero(&st, sizeof(st));
    return 0;
}

int32_t gantry_native_ct_eq(
    const uint8_t *a, size_t a_len,
    const uint8_t *b, size_t b_len
) {
    if (!ensure_init()) {
        return 0;
    }
    if (a_len != b_len) {
        return 0;
    }
    if (a_len == 0) {
        return 1;
    }
    if (!a || !b) {
        return 0;
    }
    return sodium_memcmp(a, b, a_len) == 0 ? 1 : 0;
}

int32_t gantry_native_random_bytes(uint8_t *out, size_t out_len) {
    if (!ensure_init()) {
        return -1;
    }
    if (out_len == 0) {
        return 0;
    }
    if (!out) {
        return -1;
    }
    randombytes_buf(out, out_len);
    return 0;
}

int32_t gantry_native_argon2id(
    const uint8_t *pw, size_t pw_len,
    const uint8_t *salt, size_t salt_len,
    uint32_t mem_kib, uint32_t ops,
    uint8_t *out, size_t out_len
) {
    if (!ensure_init() || !salt || !out) {
        return -1;
    }
    if (salt_len != crypto_pwhash_argon2id_SALTBYTES) {
        return -1;
    }
    if (out_len < crypto_pwhash_argon2id_BYTES_MIN || out_len > 1024) {
        return -1;
    }
    if (ops < crypto_pwhash_argon2id_OPSLIMIT_MIN) {
        return -1;
    }
    size_t memlimit = (size_t)mem_kib * 1024ULL;
    if (memlimit < crypto_pwhash_argon2id_MEMLIMIT_MIN) {
        return -1;
    }
    const char *p = (pw && pw_len > 0) ? (const char *)pw : (const char *)&EMPTY_BYTE;
    pthread_mutex_lock(&g_argon2_mu);
    int rc = crypto_pwhash(
            out,
            (unsigned long long)out_len,
            p,
            (unsigned long long)pw_len,
            salt,
            (unsigned long long)ops,
            memlimit,
            crypto_pwhash_ALG_ARGON2ID13);
    pthread_mutex_unlock(&g_argon2_mu);
    if (rc != 0) {
        return -1;
    }
    return 0;
}

int32_t gantry_native_bcrypt_verify(
    const uint8_t *pw, size_t pw_len,
    const uint8_t *stored, size_t stored_len
) {
    if (!ensure_init() || !stored) {
        return 0;
    }
    if (stored_len < 59 || stored_len >= 128) {
        return 0;
    }
    if (stored[0] != '$' || stored[1] != '2' ||
        (stored[2] != 'a' && stored[2] != 'b' && stored[2] != 'y') ||
        stored[3] != '$') {
        return 0;
    }
    /* Reject embedded NULs in password or stored hash */
    for (size_t i = 0; i < pw_len; i++) {
        if (pw[i] == 0) {
            return 0;
        }
    }
    for (size_t i = 0; i < stored_len; i++) {
        if (stored[i] == 0) {
            return 0;
        }
    }
    /* bcrypt uses at most 72 bytes of password */
    char pw_buf[80];
    size_t copy_len = pw_len < 72 ? pw_len : 72;
    if (copy_len > 0 && pw) {
        memcpy(pw_buf, pw, copy_len);
    }
    pw_buf[copy_len] = '\0';

    char hash_buf[128];
    memcpy(hash_buf, stored, stored_len);
    hash_buf[stored_len] = '\0';

    struct crypt_data cdata;
    memset(&cdata, 0, sizeof(cdata));
    int32_t ok = 0;
    char *computed = crypt_r(pw_buf, hash_buf, &cdata);
    if (computed && computed[0] != '*') {
        size_t comp_len = strlen(computed);
        if (comp_len == stored_len &&
            sodium_memcmp(computed, hash_buf, stored_len) == 0) {
            ok = 1;
        }
    }
    sodium_memzero(pw_buf, sizeof(pw_buf));
    sodium_memzero(hash_buf, sizeof(hash_buf));
    sodium_memzero(&cdata, sizeof(cdata));
    return ok;
}

int32_t gantry_native_aes256gcm_seal(
    const uint8_t *key, size_t key_len,
    const uint8_t *nonce, size_t nonce_len,
    const uint8_t *aad, size_t aad_len,
    const uint8_t *plain, size_t plain_len,
    uint8_t *out, size_t out_cap,
    uint64_t *out_len
) {
    if (!ensure_init() || !key || !nonce || !out || !out_len) {
        return -1;
    }
    if (key_len != 32 || nonce_len != 12) {
        return -1;
    }
    if (out_cap < plain_len + 16) {
        return -1;
    }
    EVP_CIPHER_CTX *ctx = EVP_CIPHER_CTX_new();
    if (!ctx) {
        return -1;
    }
    int ok = 0;
    int len = 0;
    size_t total = 0;
    if (EVP_EncryptInit_ex(ctx, EVP_aes_256_gcm(), NULL, NULL, NULL) == 1 &&
        EVP_CIPHER_CTX_ctrl(ctx, EVP_CTRL_GCM_SET_IVLEN, 12, NULL) == 1 &&
        EVP_EncryptInit_ex(ctx, NULL, NULL, key, nonce) == 1) {
        ok = 1;
        if (aad && aad_len > 0) {
            if (EVP_EncryptUpdate(ctx, NULL, &len, aad, (int)aad_len) != 1) {
                ok = 0;
            }
        }
        if (ok && plain && plain_len > 0) {
            if (EVP_EncryptUpdate(ctx, out, &len, plain, (int)plain_len) != 1) {
                ok = 0;
            } else {
                total += (size_t)len;
            }
        }
        if (ok) {
            if (EVP_EncryptFinal_ex(ctx, out + total, &len) != 1) {
                ok = 0;
            } else {
                total += (size_t)len;
            }
        }
        if (ok) {
            if (EVP_CIPHER_CTX_ctrl(ctx, EVP_CTRL_GCM_GET_TAG, 16, out + total) != 1) {
                ok = 0;
            } else {
                total += 16;
            }
        }
    }
    EVP_CIPHER_CTX_free(ctx);
    if (!ok) {
        sodium_memzero(out, out_cap);
        *out_len = 0;
        return -1;
    }
    *out_len = (uint64_t)total;
    return 0;
}

int32_t gantry_native_aes256gcm_open(
    const uint8_t *key, size_t key_len,
    const uint8_t *nonce, size_t nonce_len,
    const uint8_t *aad, size_t aad_len,
    const uint8_t *sealed, size_t sealed_len,
    uint8_t *out, size_t out_cap,
    uint64_t *out_len
) {
    if (!ensure_init() || !key || !nonce || !sealed || !out_len) {
        return -1;
    }
    if (key_len != 32 || nonce_len != 12 || sealed_len < 16) {
        return -1;
    }
    size_t ct_len = sealed_len - 16;
    if (out_cap < ct_len) {
        return -1;
    }
    if (ct_len > 0 && !out) {
        return -1;
    }
    EVP_CIPHER_CTX *ctx = EVP_CIPHER_CTX_new();
    if (!ctx) {
        return -1;
    }
    int ok = 0;
    int len = 0;
    size_t total = 0;
    uint8_t *dst = (out && out_cap > 0) ? out : (uint8_t *)&EMPTY_BYTE;
    if (EVP_DecryptInit_ex(ctx, EVP_aes_256_gcm(), NULL, NULL, NULL) == 1 &&
        EVP_CIPHER_CTX_ctrl(ctx, EVP_CTRL_GCM_SET_IVLEN, 12, NULL) == 1 &&
        EVP_DecryptInit_ex(ctx, NULL, NULL, key, nonce) == 1) {
        ok = 1;
        if (aad && aad_len > 0) {
            if (EVP_DecryptUpdate(ctx, NULL, &len, aad, (int)aad_len) != 1) {
                ok = 0;
            }
        }
        if (ok && ct_len > 0) {
            if (EVP_DecryptUpdate(ctx, dst, &len, sealed, (int)ct_len) != 1) {
                ok = 0;
            } else {
                total += (size_t)len;
            }
        }
        if (ok) {
            uint8_t tag[16];
            memcpy(tag, sealed + ct_len, 16);
            if (EVP_CIPHER_CTX_ctrl(ctx, EVP_CTRL_GCM_SET_TAG, 16, tag) != 1 ||
                EVP_DecryptFinal_ex(ctx, dst + total, &len) <= 0) {
                ok = 0;
            } else {
                total += (size_t)len;
            }
            sodium_memzero(tag, sizeof(tag));
        }
    }
    EVP_CIPHER_CTX_free(ctx);
    if (!ok) {
        if (out && out_cap > 0) {
            sodium_memzero(out, out_cap);
        }
        *out_len = 0;
        return -1;
    }
    *out_len = (uint64_t)total;
    return 0;
}

/* -------------------------------------------------------------------------- */
/* Lossy WebP, AVIF & HEIF Image Codecs (lazy dlopen: zero startup RSS)       */
/* -------------------------------------------------------------------------- */

static void *dlopen_first(const char *label, const char *const *names) {
    char errs[1024] = "";
    size_t len = 0;
    for (size_t i = 0; names[i] != NULL; i++) {
        void *h = dlopen(names[i], RTLD_LAZY | RTLD_LOCAL);
        if (h) {
            return h;
        }
        const char *e = dlerror();
        int n = snprintf(errs + len, sizeof(errs) - len, "%s%s",
                         len ? "; " : "", e ? e : "unknown error");
        if (n > 0) {
            len += (size_t)n;
            if (len >= sizeof(errs)) {
                len = sizeof(errs) - 1;
            }
        }
    }
    fprintf(stderr, "gantry_native: failed to load %s: %s\n", label, errs);
    return NULL;
}

typedef struct {
    size_t (*encode_rgba)(const uint8_t *, int, int, int, float, uint8_t **);
    void (*free_fn)(void *);
    int ok;
} WebpApi;

static pthread_once_t g_webp_once = PTHREAD_ONCE_INIT;
static WebpApi g_webp;

static void load_webp_once(void) {
    static const char *const names[] = { "libwebp.so.7", "libwebp.so", "libwebp.dylib", NULL };
    void *h = dlopen_first("libwebp", names);
    if (!h) {
        return;
    }
    g_webp.encode_rgba = (size_t (*)(const uint8_t *, int, int, int, float, uint8_t **))dlsym(h, "WebPEncodeRGBA");
    g_webp.free_fn = (void (*)(void *))dlsym(h, "WebPFree");
    if (g_webp.encode_rgba && g_webp.free_fn) {
        g_webp.ok = 1;
    } else {
        fprintf(stderr, "gantry_native: libwebp loaded but required symbols are missing\n");
    }
}

static int ensure_webp(void) {
    pthread_once(&g_webp_once, load_webp_once);
    return g_webp.ok;
}

typedef struct {
    const char *(*version)(void);
    avifImage *(*image_create)(uint32_t, uint32_t, uint32_t, avifPixelFormat);
    void (*image_destroy)(avifImage *);
    void (*rgb_set_defaults)(avifRGBImage *, const avifImage *);
    avifResult (*rgb_to_yuv)(avifImage *, const avifRGBImage *);
    avifEncoder *(*encoder_create)(void);
    void (*encoder_destroy)(avifEncoder *);
    avifResult (*encoder_write)(avifEncoder *, const avifImage *, avifRWData *);
    void (*rw_data_free)(avifRWData *);
    int ok;
} AvifApi;

static pthread_once_t g_avif_once = PTHREAD_ONCE_INIT;
static AvifApi g_avif;

static void load_avif_once(void) {
    static const char *const names[] = { "libavif.so.16", "libavif.16.dylib", NULL };
    void *h = dlopen_first("libavif", names);
    if (!h) {
        return;
    }
    g_avif.version = (const char *(*)(void))dlsym(h, "avifVersion");
    g_avif.image_create = (avifImage *(*)(uint32_t, uint32_t, uint32_t, avifPixelFormat))dlsym(h, "avifImageCreate");
    g_avif.image_destroy = (void (*)(avifImage *))dlsym(h, "avifImageDestroy");
    g_avif.rgb_set_defaults = (void (*)(avifRGBImage *, const avifImage *))dlsym(h, "avifRGBImageSetDefaults");
    g_avif.rgb_to_yuv = (avifResult (*)(avifImage *, const avifRGBImage *))dlsym(h, "avifImageRGBToYUV");
    g_avif.encoder_create = (avifEncoder *(*)(void))dlsym(h, "avifEncoderCreate");
    g_avif.encoder_destroy = (void (*)(avifEncoder *))dlsym(h, "avifEncoderDestroy");
    g_avif.encoder_write = (avifResult (*)(avifEncoder *, const avifImage *, avifRWData *))dlsym(h, "avifEncoderWrite");
    g_avif.rw_data_free = (void (*)(avifRWData *))dlsym(h, "avifRWDataFree");
    if (g_avif.version && g_avif.image_create && g_avif.image_destroy && g_avif.rgb_set_defaults &&
        g_avif.rgb_to_yuv && g_avif.encoder_create && g_avif.encoder_destroy &&
        g_avif.encoder_write && g_avif.rw_data_free) {
        const char *ver = g_avif.version();
        char want_prefix[16];
        snprintf(want_prefix, sizeof(want_prefix), "%d.", AVIF_VERSION_MAJOR);
        if (ver && strncmp(ver, want_prefix, strlen(want_prefix)) == 0) {
            g_avif.ok = 1;
        } else {
            fprintf(stderr, "gantry_native: libavif ABI mismatch (got %s, expected %s*)\n",
                    ver ? ver : "null", want_prefix);
        }
    } else {
        fprintf(stderr, "gantry_native: libavif loaded but required symbols are missing\n");
    }
}

static int ensure_avif(void) {
    pthread_once(&g_avif_once, load_avif_once);
    return g_avif.ok;
}

typedef struct {
    struct heif_context *(*context_alloc)(void);
    void (*context_free)(struct heif_context *);
    void (*set_max_size)(struct heif_context *, int);
    struct heif_error (*read_from_memory)(struct heif_context *, const void *, size_t, const struct heif_reading_options *);
    struct heif_error (*get_primary_handle)(struct heif_context *, struct heif_image_handle **);
    int (*handle_get_width)(const struct heif_image_handle *);
    int (*handle_get_height)(const struct heif_image_handle *);
    void (*handle_release)(const struct heif_image_handle *);
    struct heif_error (*decode_image)(const struct heif_image_handle *, struct heif_image **, enum heif_colorspace, enum heif_chroma, const struct heif_decoding_options *);
    int (*image_get_primary_width)(const struct heif_image *);
    int (*image_get_primary_height)(const struct heif_image *);
    const uint8_t *(*image_get_plane_ro)(const struct heif_image *, enum heif_channel, int *);
    void (*image_release)(const struct heif_image *);
    int ok;
} HeifApi;

static pthread_once_t g_heif_once = PTHREAD_ONCE_INIT;
static HeifApi g_heif;

static void load_heif_once(void) {
    static const char *const names[] = { "libheif.so.1", "libheif.so", "libheif.dylib", NULL };
    void *h = dlopen_first("libheif", names);
    if (!h) {
        return;
    }
    g_heif.context_alloc = (struct heif_context *(*)(void))dlsym(h, "heif_context_alloc");
    g_heif.context_free = (void (*)(struct heif_context *))dlsym(h, "heif_context_free");
    g_heif.set_max_size = (void (*)(struct heif_context *, int))dlsym(h, "heif_context_set_maximum_image_size_limit");
    g_heif.read_from_memory = (struct heif_error (*)(struct heif_context *, const void *, size_t, const struct heif_reading_options *))dlsym(h, "heif_context_read_from_memory_without_copy");
    g_heif.get_primary_handle = (struct heif_error (*)(struct heif_context *, struct heif_image_handle **))dlsym(h, "heif_context_get_primary_image_handle");
    g_heif.handle_get_width = (int (*)(const struct heif_image_handle *))dlsym(h, "heif_image_handle_get_width");
    g_heif.handle_get_height = (int (*)(const struct heif_image_handle *))dlsym(h, "heif_image_handle_get_height");
    g_heif.handle_release = (void (*)(const struct heif_image_handle *))dlsym(h, "heif_image_handle_release");
    g_heif.decode_image = (struct heif_error (*)(const struct heif_image_handle *, struct heif_image **, enum heif_colorspace, enum heif_chroma, const struct heif_decoding_options *))dlsym(h, "heif_decode_image");
    g_heif.image_get_primary_width = (int (*)(const struct heif_image *))dlsym(h, "heif_image_get_primary_width");
    g_heif.image_get_primary_height = (int (*)(const struct heif_image *))dlsym(h, "heif_image_get_primary_height");
    g_heif.image_get_plane_ro = (const uint8_t *(*)(const struct heif_image *, enum heif_channel, int *))dlsym(h, "heif_image_get_plane_readonly");
    g_heif.image_release = (void (*)(const struct heif_image *))dlsym(h, "heif_image_release");
    if (g_heif.context_alloc && g_heif.context_free && g_heif.set_max_size &&
        g_heif.read_from_memory && g_heif.get_primary_handle &&
        g_heif.handle_get_width && g_heif.handle_get_height && g_heif.handle_release &&
        g_heif.decode_image && g_heif.image_get_primary_width &&
        g_heif.image_get_primary_height && g_heif.image_get_plane_ro && g_heif.image_release) {
        g_heif.ok = 1;
    } else {
        fprintf(stderr, "gantry_native: libheif loaded but required symbols are missing\n");
    }
}

static int ensure_heif(void) {
    pthread_once(&g_heif_once, load_heif_once);
    return g_heif.ok;
}

enum {
    GANTRY_BUF_WEBP = 1,
    GANTRY_BUF_AVIF = 2,
    GANTRY_BUF_PIXELS = 3
};

typedef struct {
    int kind;
    uint8_t *data;
    size_t len;
    avifRWData avif_raw;
} GantryBuf;

uint64_t gantry_native_webp_encode_rgba(
    const uint8_t *rgba, size_t rgba_len,
    uint32_t w, uint32_t h,
    uint32_t quality,
    uint64_t *out_len
) {
    if (!rgba || !out_len || w == 0 || h == 0 || !ensure_webp()) {
        return 0;
    }
    if ((uint64_t)w * (uint64_t)h * 4ULL != (uint64_t)rgba_len) {
        return 0;
    }
    float q = (quality < 1) ? 1.0f : (quality > 100 ? 100.0f : (float)quality);
    uint8_t *encoded = NULL;
    size_t sz = g_webp.encode_rgba(rgba, (int)w, (int)h, (int)(w * 4U), q, &encoded);
    if (sz == 0 || !encoded) {
        if (encoded) {
            g_webp.free_fn(encoded);
        }
        return 0;
    }
    GantryBuf *buf = (GantryBuf *)calloc(1, sizeof(GantryBuf));
    if (!buf) {
        g_webp.free_fn(encoded);
        return 0;
    }
    buf->kind = GANTRY_BUF_WEBP;
    buf->data = encoded;
    buf->len = sz;
    *out_len = (uint64_t)sz;
    return (uint64_t)(uintptr_t)buf;
}

uint64_t gantry_native_avif_encode_rgba(
    const uint8_t *rgba, size_t rgba_len,
    uint32_t w, uint32_t h,
    uint32_t quality, uint32_t speed,
    uint64_t *out_len
) {
    if (!rgba || !out_len || w == 0 || h == 0 || !ensure_avif()) {
        return 0;
    }
    if ((uint64_t)w * (uint64_t)h * 4ULL != (uint64_t)rgba_len) {
        return 0;
    }
    avifImage *image = g_avif.image_create(w, h, 8, AVIF_PIXEL_FORMAT_YUV420);
    if (!image) {
        return 0;
    }
    image->colorPrimaries = AVIF_COLOR_PRIMARIES_BT709;
    image->transferCharacteristics = AVIF_TRANSFER_CHARACTERISTICS_SRGB;
    image->matrixCoefficients = AVIF_MATRIX_COEFFICIENTS_BT601;

    avifRGBImage rgb;
    g_avif.rgb_set_defaults(&rgb, image);
    rgb.format = AVIF_RGB_FORMAT_RGBA;
    rgb.depth = 8;
    rgb.pixels = (uint8_t *)rgba;
    rgb.rowBytes = w * 4U;

    if (g_avif.rgb_to_yuv(image, &rgb) != AVIF_RESULT_OK) {
        g_avif.image_destroy(image);
        return 0;
    }

    avifEncoder *encoder = g_avif.encoder_create();
    if (!encoder) {
        g_avif.image_destroy(image);
        return 0;
    }
    int q = (quality < 1) ? 1 : (quality > 100 ? 100 : (int)quality);
    int sp = (speed > 10) ? 10 : (int)speed;
    encoder->quality = q;
    encoder->qualityAlpha = q;
    encoder->speed = sp;
    encoder->maxThreads = 2;

    avifRWData raw = AVIF_DATA_EMPTY;
    avifResult res = g_avif.encoder_write(encoder, image, &raw);
    g_avif.encoder_destroy(encoder);
    g_avif.image_destroy(image);
    if (res != AVIF_RESULT_OK || raw.size == 0 || !raw.data) {
        g_avif.rw_data_free(&raw);
        return 0;
    }

    GantryBuf *buf = (GantryBuf *)calloc(1, sizeof(GantryBuf));
    if (!buf) {
        g_avif.rw_data_free(&raw);
        return 0;
    }
    buf->kind = GANTRY_BUF_AVIF;
    buf->data = raw.data;
    buf->len = raw.size;
    buf->avif_raw = raw;
    *out_len = (uint64_t)raw.size;
    return (uint64_t)(uintptr_t)buf;
}

static struct heif_context *heif_open_primary(
    const uint8_t *data, size_t data_len,
    uint64_t max_pixels,
    struct heif_image_handle **out_handle
) {
    if (!data || data_len < 12 || !out_handle || !ensure_heif()) {
        return NULL;
    }
    struct heif_context *ctx = g_heif.context_alloc();
    if (!ctx) {
        return NULL;
    }
    uint64_t side = max_pixels < 32768ULL ? max_pixels : 32768ULL;
    g_heif.set_max_size(ctx, (int)side);
    struct heif_error err = g_heif.read_from_memory(ctx, data, data_len, NULL);
    if (err.code == heif_error_Ok) {
        err = g_heif.get_primary_handle(ctx, out_handle);
    }
    if (err.code != heif_error_Ok) {
        g_heif.context_free(ctx);
        return NULL;
    }
    return ctx;
}

int32_t gantry_native_heif_size(
    const uint8_t *data, size_t data_len,
    uint32_t *out_w, uint32_t *out_h
) {
    if (!out_w || !out_h) {
        return -1;
    }
    struct heif_image_handle *handle = NULL;
    struct heif_context *ctx = heif_open_primary(data, data_len, UINT64_MAX, &handle);
    if (!ctx) {
        return -1;
    }
    int w = g_heif.handle_get_width(handle);
    int h = g_heif.handle_get_height(handle);
    g_heif.handle_release(handle);
    g_heif.context_free(ctx);
    if (w <= 0 || h <= 0) {
        return -1;
    }
    *out_w = (uint32_t)w;
    *out_h = (uint32_t)h;
    return 0;
}

uint64_t gantry_native_heif_decode_rgba(
    const uint8_t *data, size_t data_len,
    uint64_t max_pixels,
    uint32_t *out_w, uint32_t *out_h,
    uint64_t *out_len
) {
    if (!out_w || !out_h || !out_len) {
        return 0;
    }
    struct heif_image_handle *handle = NULL;
    struct heif_context *ctx = heif_open_primary(data, data_len, max_pixels, &handle);
    if (!ctx) {
        return 0;
    }
    GantryBuf *buf = NULL;
    uint8_t *pixels = NULL;
    struct heif_image *img = NULL;
    int declared_w = g_heif.handle_get_width(handle);
    int declared_h = g_heif.handle_get_height(handle);
    if (declared_w <= 0 || declared_h <= 0 ||
        (uint64_t)declared_w * (uint64_t)declared_h > max_pixels) {
        goto done;
    }
    struct heif_error err = g_heif.decode_image(
        handle, &img, heif_colorspace_RGB, heif_chroma_interleaved_RGBA, NULL);
    if (err.code != heif_error_Ok || !img) {
        goto done;
    }
    int w = g_heif.image_get_primary_width(img);
    int h = g_heif.image_get_primary_height(img);
    int stride = 0;
    const uint8_t *plane = g_heif.image_get_plane_ro(img, heif_channel_interleaved, &stride);
    if (!plane || w <= 0 || h <= 0 || stride < w * 4 ||
        (uint64_t)w * (uint64_t)h > max_pixels) {
        goto done;
    }
    size_t row = (size_t)w * 4U;
    size_t total = row * (size_t)h;
    pixels = (uint8_t *)malloc(total);
    buf = (GantryBuf *)calloc(1, sizeof(GantryBuf));
    if (!pixels || !buf) {
        free(pixels);
        free(buf);
        buf = NULL;
        goto done;
    }
    for (int y = 0; y < h; y++) {
        memcpy(pixels + (size_t)y * row, plane + (size_t)y * (size_t)stride, row);
    }
    buf->kind = GANTRY_BUF_PIXELS;
    buf->data = pixels;
    buf->len = total;
    *out_w = (uint32_t)w;
    *out_h = (uint32_t)h;
    *out_len = (uint64_t)total;

done:
    if (img) {
        g_heif.image_release(img);
    }
    g_heif.handle_release(handle);
    g_heif.context_free(ctx);
    return (uint64_t)(uintptr_t)buf;
}

int32_t gantry_native_buf_copy_and_free(
    uint64_t handle,
    uint8_t *dst, size_t dst_len
) {
    if (handle == 0) {
        return -1;
    }
    GantryBuf *buf = (GantryBuf *)(uintptr_t)handle;
    int32_t rc = 0;
    if (!dst || dst_len < buf->len) {
        rc = -1;
    } else if (buf->len > 0) {
        memcpy(dst, buf->data, buf->len);
    }
    if (buf->kind == GANTRY_BUF_WEBP && g_webp.free_fn) {
        g_webp.free_fn(buf->data);
    } else if (buf->kind == GANTRY_BUF_AVIF && g_avif.rw_data_free) {
        g_avif.rw_data_free(&buf->avif_raw);
    } else if (buf->kind == GANTRY_BUF_PIXELS) {
        free(buf->data);
    }
    free(buf);
    return rc;
}

/* -------------------------------------------------------------------------- */
/* Audited Outbound HTTP/HTTPS Client (libcurl + OpenSSL + system CAs)        */
/* -------------------------------------------------------------------------- */

typedef struct {
    uint8_t *data;
    size_t len;
    size_t cap;
    size_t max_bytes;
    int overflow;
} DynBuf;

static int dynbuf_append(DynBuf *b, const uint8_t *src, size_t n) {
    if (n == 0) {
        return 1;
    }
    if (b->max_bytes > 0 && b->len + n > b->max_bytes) {
        b->overflow = 1;
        return 0;
    }
    if (b->len + n > b->cap) {
        size_t next = b->cap ? b->cap * 2 : 4096;
        while (next < b->len + n) {
            next *= 2;
        }
        uint8_t *grown = (uint8_t *)realloc(b->data, next);
        if (!grown) {
            return 0;
        }
        b->data = grown;
        b->cap = next;
    }
    memcpy(b->data + b->len, src, n);
    b->len += n;
    return 1;
}

static size_t curl_write_body(char *ptr, size_t size, size_t nmemb, void *userdata) {
    DynBuf *b = (DynBuf *)userdata;
    size_t n = size * nmemb;
    if (!dynbuf_append(b, (const uint8_t *)ptr, n)) {
        return 0;
    }
    return n;
}

static size_t curl_write_header(char *ptr, size_t size, size_t nmemb, void *userdata) {
    DynBuf *b = (DynBuf *)userdata;
    size_t n = size * nmemb;
    /* Reset header buffer on a new HTTP/ status line (e.g. after 100 Continue) */
    if (n >= 5 && memcmp(ptr, "HTTP/", 5) == 0) {
        b->len = 0;
        return n;
    }
    const char *colon = (const char *)memchr(ptr, ':', n);
    if (!colon) {
        return n;
    }
    size_t name_len = (size_t)(colon - ptr);
    const char *val = colon + 1;
    size_t val_len = n - name_len - 1;
    while (val_len > 0 && (*val == ' ' || *val == '\t')) {
        val++;
        val_len--;
    }
    while (val_len > 0 && (val[val_len - 1] == '\r' || val[val_len - 1] == '\n' || val[val_len - 1] == ' ' || val[val_len - 1] == '\t')) {
        val_len--;
    }
    uint8_t nul = 0;
    if (!dynbuf_append(b, (const uint8_t *)ptr, name_len) ||
        !dynbuf_append(b, &nul, 1) ||
        !dynbuf_append(b, (const uint8_t *)val, val_len) ||
        !dynbuf_append(b, &nul, 1)) {
        return 0;
    }
    return n;
}

typedef struct {
    DynBuf hdrs;
    DynBuf body;
} GantryCurlResp;

/* Error codes returned in *out_err_code:
 * 0 = OK
 * 1 = InvalidUrl
 * 2 = Dns
 * 3 = Connect
 * 4 = Tls
 * 5 = Timeout
 * 6 = BodyTooLarge
 * 7 = Transport
 */
uint64_t gantry_native_curl_request(
    const uint8_t *method, size_t method_len,
    const uint8_t *url, size_t url_len,
    const uint8_t *packed_hdrs, size_t packed_hdrs_len,
    const uint8_t *body, size_t body_len,
    uint64_t connect_ms,
    uint64_t total_ms,
    uint64_t max_bytes,
    uint32_t *out_status,
    uint64_t *out_hdr_len,
    uint64_t *out_body_len,
    int32_t *out_err_code
) {
    if (out_status) *out_status = 0;
    if (out_hdr_len) *out_hdr_len = 0;
    if (out_body_len) *out_body_len = 0;
    if (out_err_code) *out_err_code = 7;

    if (!ensure_init() || !url || url_len == 0 || !method || method_len == 0) {
        if (out_err_code) *out_err_code = 1;
        return 0;
    }

    char *url_c = (char *)malloc(url_len + 1);
    char *method_c = (char *)malloc(method_len + 1);
    if (!url_c || !method_c) {
        free(url_c);
        free(method_c);
        return 0;
    }
    memcpy(url_c, url, url_len);
    url_c[url_len] = '\0';
    memcpy(method_c, method, method_len);
    method_c[method_len] = '\0';

    CURL *curl = curl_easy_init();
    if (!curl) {
        free(url_c);
        free(method_c);
        return 0;
    }

    GantryCurlResp *resp = (GantryCurlResp *)calloc(1, sizeof(GantryCurlResp));
    if (!resp) {
        curl_easy_cleanup(curl);
        free(url_c);
        free(method_c);
        return 0;
    }
    resp->hdrs.max_bytes = 262144;
    resp->body.max_bytes = (size_t)max_bytes;

    struct curl_slist *hdr_list = NULL;
    if (packed_hdrs && packed_hdrs_len > 0) {
        size_t pos = 0;
        while (pos < packed_hdrs_len) {
            const uint8_t *end = (const uint8_t *)memchr(packed_hdrs + pos, 0, packed_hdrs_len - pos);
            size_t seg_len = end ? (size_t)(end - (packed_hdrs + pos)) : (packed_hdrs_len - pos);
            if (seg_len > 0) {
                char *line = (char *)malloc(seg_len + 1);
                if (line) {
                    memcpy(line, packed_hdrs + pos, seg_len);
                    line[seg_len] = '\0';
                    hdr_list = curl_slist_append(hdr_list, line);
                    free(line);
                }
            }
            pos += seg_len + 1;
        }
    }

    curl_easy_setopt(curl, CURLOPT_URL, url_c);
    curl_easy_setopt(curl, CURLOPT_CUSTOMREQUEST, method_c);
    if (strcmp(method_c, "HEAD") == 0) {
        curl_easy_setopt(curl, CURLOPT_NOBODY, 1L);
    }
    if (hdr_list) {
        curl_easy_setopt(curl, CURLOPT_HTTPHEADER, hdr_list);
    }
    if (body && body_len > 0) {
        curl_easy_setopt(curl, CURLOPT_POSTFIELDS, (const char *)body);
        curl_easy_setopt(curl, CURLOPT_POSTFIELDSIZE_LARGE, (curl_off_t)body_len);
    }
    curl_easy_setopt(curl, CURLOPT_PROTOCOLS_STR, "http,https");
    curl_easy_setopt(curl, CURLOPT_SSL_VERIFYPEER, 1L);
    curl_easy_setopt(curl, CURLOPT_SSL_VERIFYHOST, 2L);
    curl_easy_setopt(curl, CURLOPT_FOLLOWLOCATION, 0L);
    curl_easy_setopt(curl, CURLOPT_NOSIGNAL, 1L);
    curl_easy_setopt(curl, CURLOPT_ACCEPT_ENCODING, "");
    if (connect_ms > 0) {
        curl_easy_setopt(curl, CURLOPT_CONNECTTIMEOUT_MS, (long)connect_ms);
    }
    if (total_ms > 0) {
        curl_easy_setopt(curl, CURLOPT_TIMEOUT_MS, (long)total_ms);
    }
    curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, curl_write_body);
    curl_easy_setopt(curl, CURLOPT_WRITEDATA, &resp->body);
    curl_easy_setopt(curl, CURLOPT_HEADERFUNCTION, curl_write_header);
    curl_easy_setopt(curl, CURLOPT_HEADERDATA, &resp->hdrs);

    CURLcode code = curl_easy_perform(curl);
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);

    curl_slist_free_all(hdr_list);
    curl_easy_cleanup(curl);
    free(url_c);
    free(method_c);

    if (code != CURLE_OK) {
        int32_t mapped = 7;
        if (resp->body.overflow) {
            mapped = 6;
        } else {
            switch (code) {
                case CURLE_URL_MALFORMAT:
                case CURLE_UNSUPPORTED_PROTOCOL:
                    mapped = 1;
                    break;
                case CURLE_COULDNT_RESOLVE_HOST:
                case CURLE_COULDNT_RESOLVE_PROXY:
                    mapped = 2;
                    break;
                case CURLE_COULDNT_CONNECT:
                    mapped = 3;
                    break;
                case CURLE_SSL_CONNECT_ERROR:
                case CURLE_PEER_FAILED_VERIFICATION:
                case CURLE_SSL_CERTPROBLEM:
                case CURLE_SSL_CIPHER:
                case CURLE_SSL_CACERT_BADFILE:
                case CURLE_SSL_ISSUER_ERROR:
                    mapped = 4;
                    break;
                case CURLE_OPERATION_TIMEDOUT:
                    mapped = 5;
                    break;
                default:
                    mapped = 7;
                    break;
            }
        }
        if (out_err_code) *out_err_code = mapped;
        free(resp->hdrs.data);
        free(resp->body.data);
        free(resp);
        return 0;
    }

    if (out_status) *out_status = (uint32_t)status;
    if (out_hdr_len) *out_hdr_len = (uint64_t)resp->hdrs.len;
    if (out_body_len) *out_body_len = (uint64_t)resp->body.len;
    if (out_err_code) *out_err_code = 0;
    return (uint64_t)(uintptr_t)resp;
}

int32_t gantry_native_curl_copy_and_free(
    uint64_t handle,
    uint8_t *hdr_dst, size_t hdr_len,
    uint8_t *body_dst, size_t body_len
) {
    if (handle == 0) {
        return -1;
    }
    GantryCurlResp *resp = (GantryCurlResp *)(uintptr_t)handle;
    int32_t rc = 0;
    if (hdr_len < resp->hdrs.len || body_len < resp->body.len) {
        rc = -1;
    } else {
        if (resp->hdrs.len > 0 && hdr_dst) {
            memcpy(hdr_dst, resp->hdrs.data, resp->hdrs.len);
        }
        if (resp->body.len > 0 && body_dst) {
            memcpy(body_dst, resp->body.data, resp->body.len);
        }
    }
    free(resp->hdrs.data);
    free(resp->body.data);
    free(resp);
    return rc;
}

/* -------------------------------------------------------------------------- */
/* SMTP Delivery (libcurl)                                                    */
/* -------------------------------------------------------------------------- */

typedef struct {
    const uint8_t *data;
    size_t len;
    size_t pos;
} GantrySmtpBuf;

static size_t smtp_read_cb(char *ptr, size_t size, size_t nmemb, void *userdata) {
    GantrySmtpBuf *b = (GantrySmtpBuf *)userdata;
    if (!b || b->pos >= b->len) {
        return 0;
    }
    size_t cap = size * nmemb;
    size_t rem = b->len - b->pos;
    size_t n = rem < cap ? rem : cap;
    memcpy(ptr, b->data + b->pos, n);
    b->pos += n;
    return n;
}

static int has_ctl_or_nul(const uint8_t *buf, size_t len) {
    if (!buf) return 0;
    for (size_t i = 0; i < len; i++) {
        if (buf[i] == 0 || buf[i] == '\r' || buf[i] == '\n') {
            return 1;
        }
    }
    return 0;
}

int32_t gantry_native_smtp_send(
    const uint8_t *url, size_t url_len,
    const uint8_t *username, size_t username_len,
    const uint8_t *password, size_t password_len,
    const uint8_t *mail_from, size_t mail_from_len,
    const uint8_t *mail_to, size_t mail_to_len,
    const uint8_t *payload, size_t payload_len,
    int32_t tls_mode,
    uint64_t timeout_ms
) {
    if (!ensure_init() || !url || url_len == 0 || !mail_from || mail_from_len == 0 || !mail_to || mail_to_len == 0 || !payload) {
        return -1;
    }
    if (has_ctl_or_nul(url, url_len) ||
        has_ctl_or_nul(mail_from, mail_from_len) ||
        has_ctl_or_nul(mail_to, mail_to_len) ||
        has_ctl_or_nul(username, username_len) ||
        has_ctl_or_nul(password, password_len)) {
        return -1;
    }
    char *url_c = (char *)malloc(url_len + 1);
    char *from_c = (char *)malloc(mail_from_len + 1);
    char *to_c = (char *)malloc(mail_to_len + 1);
    char *user_c = username && username_len > 0 ? (char *)malloc(username_len + 1) : NULL;
    char *pass_c = password && password_len > 0 ? (char *)malloc(password_len + 1) : NULL;
    if (!url_c || !from_c || !to_c || (username_len > 0 && !user_c) || (password_len > 0 && !pass_c)) {
        free(url_c); free(from_c); free(to_c);
        if (user_c) { sodium_memzero(user_c, username_len + 1); free(user_c); }
        if (pass_c) { sodium_memzero(pass_c, password_len + 1); free(pass_c); }
        return -2;
    }
    memcpy(url_c, url, url_len); url_c[url_len] = '\0';
    memcpy(from_c, mail_from, mail_from_len); from_c[mail_from_len] = '\0';
    memcpy(to_c, mail_to, mail_to_len); to_c[mail_to_len] = '\0';
    if (user_c) { memcpy(user_c, username, username_len); user_c[username_len] = '\0'; }
    if (pass_c) { memcpy(pass_c, password, password_len); pass_c[password_len] = '\0'; }

    CURL *curl = curl_easy_init();
    if (!curl) {
        free(url_c); free(from_c); free(to_c);
        if (user_c) { sodium_memzero(user_c, username_len + 1); free(user_c); }
        if (pass_c) { sodium_memzero(pass_c, password_len + 1); free(pass_c); }
        return -3;
    }

    struct curl_slist *recipients = curl_slist_append(NULL, to_c);
    GantrySmtpBuf sbuf = { payload, payload_len, 0 };

    curl_easy_setopt(curl, CURLOPT_URL, url_c);
    curl_easy_setopt(curl, CURLOPT_MAIL_FROM, from_c);
    curl_easy_setopt(curl, CURLOPT_MAIL_RCPT, recipients);
    curl_easy_setopt(curl, CURLOPT_READFUNCTION, smtp_read_cb);
    curl_easy_setopt(curl, CURLOPT_READDATA, &sbuf);
    curl_easy_setopt(curl, CURLOPT_UPLOAD, 1L);
    curl_easy_setopt(curl, CURLOPT_NOSIGNAL, 1L);
    long tms = timeout_ms > 0 ? (long)timeout_ms : 15000L;
    curl_easy_setopt(curl, CURLOPT_CONNECTTIMEOUT_MS, tms < 10000L ? tms : 10000L);
    curl_easy_setopt(curl, CURLOPT_TIMEOUT_MS, tms);

    if (tls_mode == 0) {
        curl_easy_setopt(curl, CURLOPT_USE_SSL, (long)CURLUSESSL_ALL);
        curl_easy_setopt(curl, CURLOPT_SSL_VERIFYPEER, 1L);
        curl_easy_setopt(curl, CURLOPT_SSL_VERIFYHOST, 2L);
    } else if (tls_mode == 1) {
        curl_easy_setopt(curl, CURLOPT_USE_SSL, (long)CURLUSESSL_TRY);
        curl_easy_setopt(curl, CURLOPT_SSL_VERIFYPEER, 1L);
        curl_easy_setopt(curl, CURLOPT_SSL_VERIFYHOST, 2L);
    } else {
        curl_easy_setopt(curl, CURLOPT_USE_SSL, (long)CURLUSESSL_NONE);
    }
    if (user_c) curl_easy_setopt(curl, CURLOPT_USERNAME, user_c);
    if (pass_c) curl_easy_setopt(curl, CURLOPT_PASSWORD, pass_c);

    CURLcode res = curl_easy_perform(curl);

    curl_slist_free_all(recipients);
    curl_easy_cleanup(curl);
    free(url_c); free(from_c); free(to_c);
    if (user_c) { sodium_memzero(user_c, username_len + 1); free(user_c); }
    if (pass_c) { sodium_memzero(pass_c, password_len + 1); free(pass_c); }

    return (res == CURLE_OK) ? 0 : -(int32_t)res;
}

/* -------------------------------------------------------------------------- */
/* Socket Peer IP & Host Resolution                                           */
/* -------------------------------------------------------------------------- */

static int format_sockaddr_ip(const struct sockaddr *sa, char *buf, size_t cap) {
    if (!sa || !buf || cap < INET6_ADDRSTRLEN) {
        return 0;
    }
    if (sa->sa_family == AF_INET) {
        const struct sockaddr_in *sin = (const struct sockaddr_in *)sa;
        if (inet_ntop(AF_INET, &sin->sin_addr, buf, (socklen_t)cap)) {
            return (int)strlen(buf);
        }
        return 0;
    }
    if (sa->sa_family == AF_INET6) {
        const struct sockaddr_in6 *sin6 = (const struct sockaddr_in6 *)sa;
        const uint8_t *b = sin6->sin6_addr.s6_addr;
        /* Unmap IPv4-mapped IPv6 ::ffff:a.b.c.d -> a.b.c.d */
        if (b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 0 &&
            b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 &&
            b[8] == 0 && b[9] == 0 && b[10] == 0xff && b[11] == 0xff) {
            struct in_addr v4;
            memcpy(&v4, b + 12, 4);
            if (inet_ntop(AF_INET, &v4, buf, (socklen_t)cap)) {
                return (int)strlen(buf);
            }
            return 0;
        }
        if (inet_ntop(AF_INET6, &sin6->sin6_addr, buf, (socklen_t)cap)) {
            return (int)strlen(buf);
        }
    }
    return 0;
}

enum { KEPT_FREE_BYTES = 256 * 1024, MAX_ARENAS = 2 };

int32_t gantry_native_keep_little_free_memory(void) {
#ifdef __GLIBC__
    int32_t ok = mallopt(M_TRIM_THRESHOLD, KEPT_FREE_BYTES);
#ifdef M_ARENA_MAX
    if (getenv("MALLOC_ARENA_MAX") == NULL) {
        (void)mallopt(M_ARENA_MAX, MAX_ARENAS);
    }
#endif
    return ok;
#else
    return 0;
#endif
}

static pthread_mutex_t g_bell_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t g_bell_cv;
static pthread_once_t g_bell_once = PTHREAD_ONCE_INIT;
static uint64_t g_bell_rings[64];
static uint64_t g_bells_rung = 0;
static int g_parent_gone = 0;

static void bell_init(void) {
    pthread_condattr_t attr;
    pthread_condattr_init(&attr);
    pthread_condattr_setclock(&attr, CLOCK_MONOTONIC);
    pthread_cond_init(&g_bell_cv, &attr);
    pthread_condattr_destroy(&attr);
}

static void ring_locked(uint64_t bells) {
    for (int i = 0; i < 64; i++) {
        g_bell_rings[i] += (bells >> i) & 1;
    }
    g_bells_rung |= bells;
    pthread_cond_broadcast(&g_bell_cv);
}

static uint64_t rings_locked(uint64_t bells) {
    uint64_t sum = 0;
    for (int i = 0; i < 64; i++) {
        if ((bells >> i) & 1) {
            sum += g_bell_rings[i];
        }
    }
    return sum;
}

void gantry_native_bell_ring(uint64_t bells) {
    pthread_once(&g_bell_once, bell_init);
    pthread_mutex_lock(&g_bell_mu);
    ring_locked(bells);
    pthread_mutex_unlock(&g_bell_mu);
}

uint64_t gantry_native_bell_rings(uint64_t bells) {
    pthread_mutex_lock(&g_bell_mu);
    uint64_t rings = rings_locked(bells);
    pthread_mutex_unlock(&g_bell_mu);
    return rings;
}

uint64_t gantry_native_bells_rung(void) {
    pthread_mutex_lock(&g_bell_mu);
    uint64_t rung = g_bells_rung;
    pthread_mutex_unlock(&g_bell_mu);
    return rung;
}

int32_t gantry_native_bell_wait(uint64_t bells, uint64_t heard, uint64_t timeout_ms) {
    pthread_once(&g_bell_once, bell_init);
    struct timespec until;
    clock_gettime(CLOCK_MONOTONIC, &until);
    until.tv_sec += (time_t)(timeout_ms / 1000);
    until.tv_nsec += (long)(timeout_ms % 1000) * 1000000L;
    if (until.tv_nsec >= 1000000000L) {
        until.tv_sec += 1;
        until.tv_nsec -= 1000000000L;
    }
    pthread_mutex_lock(&g_bell_mu);
    while (rings_locked(bells) == heard) {
        if (pthread_cond_timedwait(&g_bell_cv, &g_bell_mu, &until) != 0) {
            break;
        }
    }
    int32_t rang = rings_locked(bells) != heard;
    pthread_mutex_unlock(&g_bell_mu);
    return rang;
}

static void *watch_stdin(void *unused) {
    char buf[64];
    for (;;) {
        ssize_t n = read(STDIN_FILENO, buf, sizeof buf);
        if (n > 0 || (n < 0 && errno == EINTR)) {
            continue;
        }
        break;
    }
    pthread_once(&g_bell_once, bell_init);
    pthread_mutex_lock(&g_bell_mu);
    g_parent_gone = 1;
    ring_locked(UINT64_MAX);
    pthread_mutex_unlock(&g_bell_mu);
    return unused;
}

int32_t gantry_native_watch_parent(void) {
    pthread_t t;
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
    pthread_attr_setstacksize(&attr, 256 * 1024);
    int rc = pthread_create(&t, &attr, watch_stdin, NULL);
    pthread_attr_destroy(&attr);
    return rc == 0 ? 0 : -1;
}

int32_t gantry_native_parent_gone(void) {
    pthread_mutex_lock(&g_bell_mu);
    int gone = g_parent_gone;
    pthread_mutex_unlock(&g_bell_mu);
    return gone;
}

int32_t gantry_native_give_back_memory(void) {
#ifdef __GLIBC__
    return malloc_trim(0);
#else
    return 0;
#endif
}

int32_t gantry_native_peer_ip(int32_t fd, uint8_t *out, size_t out_len) {
    if (fd < 0 || !out || out_len < INET6_ADDRSTRLEN) {
        return 0;
    }
    struct sockaddr_storage ss;
    socklen_t slen = sizeof(ss);
    if (getpeername(fd, (struct sockaddr *)&ss, &slen) != 0) {
        return 0;
    }
    char tmp[INET6_ADDRSTRLEN];
    int n = format_sockaddr_ip((const struct sockaddr *)&ss, tmp, sizeof(tmp));
    if (n <= 0 || (size_t)n > out_len) {
        return 0;
    }
    memcpy(out, tmp, (size_t)n);
    return (int32_t)n;
}

typedef struct {
    char name[256];
    char addrs[1024];
    int32_t addrs_len;
    int64_t fetched_sec;
    int valid;
} GantryDnsCacheEntry;

enum {
    GANTRY_DNS_CACHE_CAP = 64,
    GANTRY_DNS_CACHE_TTL_SEC = 60
};

static pthread_mutex_t g_dns_cache_mu = PTHREAD_MUTEX_INITIALIZER;
static GantryDnsCacheEntry g_dns_cache[GANTRY_DNS_CACHE_CAP];

static int64_t monotonic_sec(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) {
        return 0;
    }
    return (int64_t)ts.tv_sec;
}

int32_t gantry_native_resolve_host(
    const uint8_t *host, size_t host_len,
    uint8_t *out, size_t out_len
) {
    if (!host || host_len == 0 || host_len > 255 || !out || out_len == 0) {
        return 0;
    }
    for (size_t i = 0; i < host_len; i++) {
        if (host[i] == 0) {
            return 0;
        }
    }
    char name[256];
    memcpy(name, host, host_len);
    name[host_len] = '\0';

    int64_t now = monotonic_sec();
    pthread_mutex_lock(&g_dns_cache_mu);
    for (size_t i = 0; i < GANTRY_DNS_CACHE_CAP; i++) {
        if (g_dns_cache[i].valid &&
            strcmp(g_dns_cache[i].name, name) == 0 &&
            now >= g_dns_cache[i].fetched_sec &&
            (now - g_dns_cache[i].fetched_sec) < GANTRY_DNS_CACHE_TTL_SEC) {
            int32_t n = g_dns_cache[i].addrs_len;
            if (n > 0 && (size_t)n <= out_len) {
                memcpy(out, g_dns_cache[i].addrs, (size_t)n);
            } else {
                n = 0;
            }
            pthread_mutex_unlock(&g_dns_cache_mu);
            return n;
        }
    }
    pthread_mutex_unlock(&g_dns_cache_mu);

    struct addrinfo hints;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC;
    hints.ai_socktype = SOCK_STREAM;

    char buf[1024];
    size_t pos = 0;
    struct addrinfo *res = NULL;
    if (getaddrinfo(name, NULL, &hints, &res) == 0 && res) {
        for (struct addrinfo *ai = res; ai != NULL; ai = ai->ai_next) {
            char tmp[INET6_ADDRSTRLEN];
            int n = format_sockaddr_ip(ai->ai_addr, tmp, sizeof(tmp));
            if (n <= 0) continue;
            size_t need = (pos > 0 ? 1 : 0) + (size_t)n;
            if (pos + need > sizeof(buf)) break;
            if (pos > 0) buf[pos++] = '\n';
            memcpy(buf + pos, tmp, (size_t)n);
            pos += (size_t)n;
        }
        freeaddrinfo(res);
    }

    int64_t done = monotonic_sec();
    pthread_mutex_lock(&g_dns_cache_mu);
    size_t slot = 0;
    int64_t oldest = done + 1;
    int found_slot = 0;
    for (size_t i = 0; i < GANTRY_DNS_CACHE_CAP; i++) {
        if (g_dns_cache[i].valid && strcmp(g_dns_cache[i].name, name) == 0) {
            slot = i;
            found_slot = 1;
            break;
        }
        if (!g_dns_cache[i].valid) {
            slot = i;
            found_slot = 1;
            break;
        }
        if (g_dns_cache[i].fetched_sec < oldest) {
            oldest = g_dns_cache[i].fetched_sec;
            slot = i;
        }
    }
    (void)found_slot;
    memcpy(g_dns_cache[slot].name, name, host_len + 1);
    if (pos > 0) {
        memcpy(g_dns_cache[slot].addrs, buf, pos);
    }
    g_dns_cache[slot].addrs_len = (int32_t)pos;
    g_dns_cache[slot].fetched_sec = done;
    g_dns_cache[slot].valid = 1;
    pthread_mutex_unlock(&g_dns_cache_mu);

    if (pos == 0 || pos > out_len) {
        return 0;
    }
    memcpy(out, buf, pos);
    return (int32_t)pos;
}
