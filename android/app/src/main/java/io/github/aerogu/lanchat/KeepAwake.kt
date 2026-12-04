package io.github.aerogu.lanchat

import android.content.Context
import android.net.wifi.WifiManager
import android.os.PowerManager
import android.util.Log

/**
 * Mantiene despiertos la CPU y el Wi-Fi mientras haya archivos ofrecidos que
 * otro equipo puede empezar a descargar, o mientras se envían (Host.keepAwake,
 * lo decide el núcleo). Con la pantalla apagada, sin esto el teléfono duerme y
 * la descarga del otro equipo no recibe respuesta o se detiene.
 */
class KeepAwake(context: Context) {
    private val wake = context.getSystemService(PowerManager::class.java)
        .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "lanchat:envio")
        .apply { setReferenceCounted(false) }

    // HIGH_PERF desactiva el ahorro de energía del Wi-Fi con la pantalla
    // apagada; en las versiones donde ya no tiene efecto, no estorba.
    @Suppress("DEPRECATION")
    private val wifi = context.getSystemService(WifiManager::class.java)
        .createWifiLock(WifiManager.WIFI_MODE_FULL_HIGH_PERF, "lanchat:envio")
        .apply { setReferenceCounted(false) }

    @Synchronized
    fun set(on: Boolean) {
        Log.i(TAG, if (on) "mantener despierto: sí" else "mantener despierto: no")
        if (on) {
            // Tope por si el núcleo no llegara a liberarlo (normalmente lo
            // libera al terminar el envío o a los 15 min de ofrecerlo).
            wake.acquire(MAX_HOLD_MS)
            wifi.acquire()
        } else {
            if (wake.isHeld) wake.release()
            if (wifi.isHeld) wifi.release()
        }
    }

    private companion object {
        const val TAG = "LanChat"
        const val MAX_HOLD_MS = 2 * 60 * 60 * 1000L
    }
}
