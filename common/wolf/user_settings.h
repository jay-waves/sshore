#pragma once

#define WOLFCRYPT_ONLY
#define WOLFSSL_WOLFSSH
#define WOLFSSH_SHELL
#define WINDOW_SZ_UPPER_BOUND (4u << 20)
#define WOLFSSL_SP_MATH_ALL
#define NO_RSA
// wolfSSH sizes its transport buffers using wolfCrypt AES types.
#define NO_AES_CBC
#define WOLFSSL_SHA512
#define WOLFSSL_SHA3
#define WOLFSSL_SHAKE128
#define WOLFSSL_SHAKE256
#define HAVE_CHACHA
#define HAVE_POLY1305
#define WOLFSSL_HAVE_MLKEM
#define WOLFSSL_NO_ML_KEM_512
#define WOLFSSL_NO_ML_KEM_1024
#define WOLFSSL_HAVE_MLDSA
#define WOLFSSL_NO_ML_DSA_44
#define WOLFSSL_NO_ML_DSA_87
#define WOLFSSH_NO_MLDSA44
#define WOLFSSH_NO_MLDSA87
#define NO_DH
#define NO_DSA
#define NO_PSK
#define NO_PWDBASED
#define NO_SHA
#define HAVE_CURVE25519
#define WOLFSSH_NO_CURVE25519_SHA256
#define NO_MD5
#define NO_DES3
#define NO_RC4
#define NO_MD4
#ifdef __linux__
#define WOLFSSL_GETRANDOM
#endif
#define NO_FILESYSTEM
