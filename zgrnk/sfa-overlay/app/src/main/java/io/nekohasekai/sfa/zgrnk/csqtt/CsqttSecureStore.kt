// SPDX-FileCopyrightText: 2026 amurcanov (original design), 2026 zgrnk fork
// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0
//
// Ported near-verbatim from amurcanov/csqtt v2.1.9's SecureStringStore.kt — framework-only
// (Android Keystore + javax.crypto), no extra Gradle dependency needed.

package io.nekohasekai.sfa.zgrnk.csqtt

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

class CsqttSecureStore(context: Context) {
    private val appContext = context.applicationContext

    companion object {
        private val keyLock = Any()
        private const val KEY_ALIAS = CsqttConstants.SecureStore.KEY_ALIAS
        private const val ANDROID_KEYSTORE = CsqttConstants.SecureStore.ANDROID_KEYSTORE
        private const val TRANSFORMATION = CsqttConstants.SecureStore.TRANSFORMATION
        private const val GCM_TAG_BITS = CsqttConstants.SecureStore.GCM_TAG_BITS
        private const val VERSION_PREFIX = CsqttConstants.SecureStore.VERSION_PREFIX
    }

    private val keyStore: KeyStore by lazy {
        KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
    }

    fun encrypt(value: String): String {
        return try {
            encryptOnce(value)
        } catch (_: Exception) {
            // If Android Keystore invalidated the alias after an OS/lockscreen change,
            // regenerate once instead of crashing the UI thread.
            synchronized(keyLock) {
                runCatching { keyStore.deleteEntry(KEY_ALIAS) }
            }
            encryptOnce(value)
        }
    }

    private fun encryptOnce(value: String): String {
        val cipher = Cipher.getInstance(TRANSFORMATION)
        cipher.init(Cipher.ENCRYPT_MODE, getOrCreateKey())
        val encrypted = cipher.doFinal(value.toByteArray(Charsets.UTF_8))
        return VERSION_PREFIX +
            Base64.encodeToString(cipher.iv, Base64.NO_WRAP) +
            ":" +
            Base64.encodeToString(encrypted, Base64.NO_WRAP)
    }

    fun decrypt(value: String?): String? {
        if (value.isNullOrBlank() || !value.startsWith(VERSION_PREFIX)) return null
        val payload = value.removePrefix(VERSION_PREFIX)
        val parts = payload.split(":", limit = 2)
        if (parts.size != 2) return null

        return runCatching {
            val iv = Base64.decode(parts[0], Base64.NO_WRAP)
            val encrypted = Base64.decode(parts[1], Base64.NO_WRAP)
            val cipher = Cipher.getInstance(TRANSFORMATION)
            cipher.init(Cipher.DECRYPT_MODE, getOrCreateKey(), GCMParameterSpec(GCM_TAG_BITS, iv))
            cipher.doFinal(encrypted).toString(Charsets.UTF_8)
        }.getOrNull()
    }

    private fun getOrCreateKey(): SecretKey {
        synchronized(keyLock) {
            val existing = keyStore.getKey(KEY_ALIAS, null) as? SecretKey
            if (existing != null) return existing

            val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, ANDROID_KEYSTORE)
            val spec = KeyGenParameterSpec.Builder(
                KEY_ALIAS,
                KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
            )
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .setRandomizedEncryptionRequired(true)
                .build()
            generator.init(spec)
            return generator.generateKey()
        }
    }
}
