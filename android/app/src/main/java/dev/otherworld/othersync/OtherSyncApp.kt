/*
 * OtherSyncApp.kt — the Application entry point (android:name=".OtherSyncApp").
 *
 * Does the things that must happen exactly once per process and before any
 * screen or service runs: create the Go core client, register the notification
 * channels, start the supporter status check, and supply the image loader that knows how to fetch thumbnails
 * through the engine. All cheap and offline — no network, no disk scan.
 */
package dev.otherworld.othersync

import android.app.Application
import coil.ImageLoader
import coil.ImageLoaderFactory
import dev.otherworld.othersync.core.OtherSyncCore
import dev.otherworld.othersync.core.otherSyncImageLoader
import dev.otherworld.othersync.service.Notifications
import dev.otherworld.othersync.supporter.Supporter

class OtherSyncApp : Application(), ImageLoaderFactory {

    override fun onCreate() {
        super.onCreate()
        OtherSyncCore.init(this)
        Notifications.ensureChannels(this)
        // Supporter status: cached tier now, Play/key check in the background.
        Supporter.init(this)
    }

    /** Coil's singleton loader, taught to resolve PreviewRequest via the facade. */
    override fun newImageLoader(): ImageLoader = otherSyncImageLoader(this)
}
