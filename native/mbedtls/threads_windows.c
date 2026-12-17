#include <winsock2.h>
#include <windows.h>
#include <libssh/callbacks.h>
#include <mbedtls/threading.h>

static void init_lock(SRWLOCK *lock) { InitializeSRWLock(lock); }
static void free_lock(SRWLOCK *lock) { (void)lock; }
static int acquire(SRWLOCK *lock) {
    AcquireSRWLockExclusive(lock);
    return 0;
}
static int release(SRWLOCK *lock) {
    ReleaseSRWLockExclusive(lock);
    return 0;
}

int crypto_thread_init(struct ssh_threads_callbacks_struct *callbacks) {
    (void)callbacks;
    mbedtls_threading_set_alt(init_lock, free_lock, acquire, release);
    return SSH_OK;
}

void crypto_thread_finalize(void) {
    mbedtls_threading_free_alt();
}
