# ProGuard/R8 rules for :app. Release builds are minified; debug builds are not.
#
# Everything here is reached by name at run time, where R8 can't see it. A
# missing rule doesn't fail the build, it crashes the release app, so test
# changes with a release build.
#
# Why each rule exists:
#  * `go.**` and `dev.otherworld.mobile.**` are looked up by name from native
#    code; renaming or removing any of it breaks the bind at runtime.
#  * Our Kotlin implementations of the generated `Listener` / `SecretStore`
#    interfaces are only ever invoked from Go, so R8 sees no Java caller and
#    would happily strip the methods.
#  * kotlinx.serialization generates synthetic `Companion.serializer()` members
#    that are also only reached reflectively.
#  * WorkManager stores each queued job with its worker's class name and creates
#    the worker from it, possibly after an update. So the names must stay the
#    same from one release to the next, including the old dev.otherworld.nimbo
#    ones in LegacyWorkers.kt, which no other code mentions.

# --- gomobile runtime + generated bindings ---------------------------------
-keep class go.** { *; }
-keep class dev.otherworld.mobile.** { *; }
-keepclasseswithmembernames class * {
    native <methods>;
}

# --- our implementations of the Go-facing callback interfaces --------------
-keep class * implements dev.otherworld.mobile.Listener { *; }
-keep class * implements dev.otherworld.mobile.SecretStore { *; }

# --- kotlinx.serialization -------------------------------------------------
-keepattributes *Annotation*, InnerClasses, Signature
-dontnote kotlinx.serialization.**
-keepclassmembers class dev.otherworld.othersync.** {
    *** Companion;
}
-keepclasseswithmembers class dev.otherworld.othersync.** {
    kotlinx.serialization.KSerializer serializer(...);
}

# --- workers WorkManager creates by their stored class name -----------------
-keep class dev.otherworld.othersync.service.SyncWorker { <init>(...); }
-keep class dev.otherworld.othersync.service.BootStartWorker { <init>(...); }
-keep class dev.otherworld.nimbo.service.SyncWorker { <init>(...); }
-keep class dev.otherworld.nimbo.service.BootStartWorker { <init>(...); }
