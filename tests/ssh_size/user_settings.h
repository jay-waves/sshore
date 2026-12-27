#pragma once

#define WOLFCRYPT_ONLY
#define WOLFSSL_WOLFSSH
#define WOLFSSL_SP_MATH_ALL
#define HAVE_ECC
#define ECC_USER_CURVES
#define ECC_TIMING_RESISTANT
#define WOLFSSL_AES_COUNTER
#define WOLFSSL_AES_DIRECT
#define NO_AES_CBC
#define NO_RSA
#define NO_DH
#define NO_DSA
#define NO_PSK
#define NO_PWDBASED
#define NO_SHA
#ifdef PROBE_25519
#define HAVE_CURVE25519
#define HAVE_ED25519
#define WOLFSSL_ED25519_STREAMING_VERIFY
#define WOLFSSL_SHA512
#else
#define NO_SHA512
#endif
#define NO_MD5
#define NO_DES3
#define NO_RC4
#define NO_MD4
#define NO_FILESYSTEM
