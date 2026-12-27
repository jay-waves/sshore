#pragma once

#define WOLFCRYPT_ONLY
#define WOLFSSL_WOLFSSH
#define WOLFSSH_SHELL
#define WINDOW_SZ_UPPER_BOUND (4u << 20)
#define WOLFSSL_SP_MATH_ALL
#define HAVE_ECC
#define ECC_USER_CURVES
#define HAVE_ECC384
#define HAVE_ECC521
#define WOLFSSL_SHA384
#define ECC_TIMING_RESISTANT
#define WOLFSSL_AES_COUNTER
#define WOLFSSL_AES_DIRECT
#define NO_AES_CBC
#define WC_RSA_BLINDING
#define NO_DH
#define NO_DSA
#define NO_PSK
#define NO_PWDBASED
#define NO_SHA
#define HAVE_CURVE25519
#define HAVE_ED25519
#define WOLFSSL_ED25519_STREAMING_VERIFY
#define WOLFSSL_SHA512
#define NO_MD5
#define NO_DES3
#define NO_RC4
#define NO_MD4
#ifdef __linux__
#define WOLFSSL_GETRANDOM
#endif
#define NO_FILESYSTEM
