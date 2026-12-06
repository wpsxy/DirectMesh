package com.directmesh.app

import android.util.Base64
import org.bouncycastle.crypto.modes.ChaCha20Poly1305
import org.bouncycastle.crypto.params.AEADParameters
import org.bouncycastle.crypto.params.KeyParameter
import org.bouncycastle.crypto.params.X25519PrivateKeyParameters
import org.bouncycastle.crypto.params.X25519PublicKeyParameters
import java.nio.ByteBuffer
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.concurrent.atomic.AtomicLong

object WireProto {
    const val PKT_PROBE_PING: Byte = 0x01
    const val PKT_PROBE_PONG: Byte = 0x02
    const val PKT_DATA: Byte = 0x03
    const val PKT_KEEPALIVE: Byte = 0x04
    const val PKT_KEEPALIVE_ACK: Byte = 0x05

    const val PATH_TAG_IPV6: Byte = 1
    const val PATH_TAG_UDP_P2P: Byte = 2
    const val PATH_TAG_UPNP: Byte = 3
    const val PATH_TAG_SYM_NAT: Byte = 4
    const val PATH_TAG_TCP: Byte = 5

    const val HEADER_LEN = 29 // 1 type + 16 senderID + 12 nonce
    const val AEAD_TAG_LEN = 16
}

data class MeshKeyPair(
    val privRaw: ByteArray,
    val pubRaw: ByteArray
) {
    val privBase64: String get() = Base64.encodeToString(privRaw, Base64.NO_WRAP)
    val pubBase64: String get() = Base64.encodeToString(pubRaw, Base64.NO_WRAP)

    companion object {
        fun generate(): MeshKeyPair {
            val priv = X25519PrivateKeyParameters(SecureRandom())
            val pub = priv.generatePublicKey()
            return MeshKeyPair(priv.encoded, pub.encoded)
        }

        fun fromPrivateBase64(b64: String): MeshKeyPair {
            val raw = Base64.decode(b64, Base64.DEFAULT)
            val priv = X25519PrivateKeyParameters(raw, 0)
            val pub = priv.generatePublicKey()
            return MeshKeyPair(priv.encoded, pub.encoded)
        }
    }
}

class PeerCipher(
    myPrivRaw: ByteArray,
    peerPubBase64: String,
    myDeviceIdHex: String,
    peerDeviceIdHex: String
) {
    private val txKey: ByteArray
    private val rxKey: ByteArray
    private val myIdBytes: ByteArray = hexToBytes(myDeviceIdHex)
    private val noncePrefix: ByteArray = ByteArray(4).also { SecureRandom().nextBytes(it) }
    private val txCounter = AtomicLong(0)

    init {
        require(myIdBytes.size == 16) { "Invalid local device_id" }
        val peerIdBytes = hexToBytes(peerDeviceIdHex)
        require(peerIdBytes.size == 16) { "Invalid peer device_id" }

        val priv = X25519PrivateKeyParameters(myPrivRaw, 0)
        val peerPubBytes = Base64.decode(peerPubBase64, Base64.DEFAULT)
        val peerPub = X25519PublicKeyParameters(peerPubBytes, 0)
        val shared = ByteArray(32)
        priv.generateSecret(peerPub, shared, 0)

        txKey = deriveDirKey(shared, myIdBytes, peerIdBytes)
        rxKey = deriveDirKey(shared, peerIdBytes, myIdBytes)
    }

    private fun deriveDirKey(shared: ByteArray, senderId: ByteArray, receiverId: ByteArray): ByteArray {
        val md = MessageDigest.getInstance("SHA-256")
        md.update("directmesh-v1-key".toByteArray(Charsets.UTF_8))
        md.update(shared)
        md.update(senderId)
        md.update(receiverId)
        return md.digest()
    }

    fun seal(pktType: Byte, plaintext: ByteArray, offset: Int = 0, length: Int = plaintext.size): ByteArray {
        val header = ByteArray(WireProto.HEADER_LEN)
        header[0] = pktType
        System.arraycopy(myIdBytes, 0, header, 1, 16)
        System.arraycopy(noncePrefix, 0, header, 17, 4)
        val seq = txCounter.incrementAndGet()
        ByteBuffer.wrap(header, 21, 8).putLong(seq)

        val nonce = header.copyOfRange(17, 29)
        val aead = ChaCha20Poly1305()
        aead.init(true, AEADParameters(KeyParameter(txKey), 128, nonce, header))

        val out = ByteArray(WireProto.HEADER_LEN + aead.getOutputSize(length))
        System.arraycopy(header, 0, out, 0, WireProto.HEADER_LEN)
        var pos = WireProto.HEADER_LEN
        pos += aead.processBytes(plaintext, offset, length, out, pos)
        pos += aead.doFinal(out, pos)
        return if (pos == out.size) out else out.copyOf(pos)
    }

    fun open(raw: ByteArray, length: Int): Pair<Byte, ByteArray>? {
        if (length < WireProto.HEADER_LEN + WireProto.AEAD_TAG_LEN) return null
        val header = raw.copyOfRange(0, WireProto.HEADER_LEN)
        val nonce = header.copyOfRange(17, 29)
        return try {
            val aead = ChaCha20Poly1305()
            aead.init(false, AEADParameters(KeyParameter(rxKey), 128, nonce, header))
            val ctLen = length - WireProto.HEADER_LEN
            val out = ByteArray(aead.getOutputSize(ctLen))
            var pos = aead.processBytes(raw, WireProto.HEADER_LEN, ctLen, out, 0)
            pos += aead.doFinal(out, pos)
            val plain = if (pos == out.size) out else out.copyOf(pos)
            Pair(header[0], plain)
        } catch (_: Exception) {
            null
        }
    }

    companion object {
        fun hexToBytes(hex: String): ByteArray {
            val clean = hex.replace("-", "").lowercase()
            val out = ByteArray(clean.length / 2)
            for (i in out.indices) {
                out[i] = clean.substring(i * 2, i * 2 + 2).toInt(16).toByte()
            }
            return out
        }

        fun bytesToHex(bytes: ByteArray, offset: Int = 0, len: Int = bytes.size): String {
            val sb = StringBuilder(len * 2)
            for (i in offset until offset + len) {
                sb.append(String.format("%02x", bytes[i].toInt() and 0xFF))
            }
            return sb.toString()
        }
    }
}
