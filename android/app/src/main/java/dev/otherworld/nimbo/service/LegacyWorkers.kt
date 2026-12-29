/*
 * LegacyWorkers.kt — the workers under their names from before the package
 * moved to dev.otherworld.othersync.
 *
 * WorkManager stores each queued job with its worker's class name, so a phone
 * that updates with sync already scheduled still asks for
 * dev.otherworld.nimbo.service.SyncWorker (and, straight after a reboot,
 * BootStartWorker). These subclasses keep those jobs running until the app is
 * next opened, when SyncWorker.enqueuePeriodic replaces the job with the new
 * class (ExistingPeriodicWorkPolicy.UPDATE). They can go once every install
 * has been opened on a release that has the new names.
 */
package dev.otherworld.nimbo.service

import android.content.Context
import androidx.work.WorkerParameters

class SyncWorker(appContext: Context, params: WorkerParameters) :
    dev.otherworld.othersync.service.SyncWorker(appContext, params)

class BootStartWorker(appContext: Context, params: WorkerParameters) :
    dev.otherworld.othersync.service.BootStartWorker(appContext, params)
