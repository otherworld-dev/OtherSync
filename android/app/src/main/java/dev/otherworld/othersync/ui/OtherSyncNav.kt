/*
 * OtherSyncNav.kt — the app's whole navigation layer: a `when` over UiState.route.
 *
 * No androidx.navigation by design (see UiState.kt). This composable also owns the
 * snackbar plumbing (state.message -> show -> vm.consumeMessage()) and system-back
 * handling for the secondary screens. Anything that needs an Activity — Custom
 * Tabs, the notification-permission dialog, settings intents — goes through the
 * OtherSyncHost provided by MainActivity, so this file stays free of Activity lookups.
 */
package dev.otherworld.othersync.ui

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Scaffold
import androidx.compose.material3.SnackbarHost
import androidx.compose.material3.SnackbarHostState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.lifecycle.compose.LifecycleResumeEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import dev.otherworld.othersync.LocalOtherSyncHost
import dev.otherworld.othersync.core.absoluteUrl
import dev.otherworld.othersync.core.isWebLink
import dev.otherworld.othersync.supporter.SupportActions
import dev.otherworld.othersync.supporter.Supporter
import dev.otherworld.othersync.supporter.SupporterViewModel
import dev.otherworld.othersync.supporter.shouldShowNudge
import dev.otherworld.othersync.ui.screens.AddFolderScreen
import dev.otherworld.othersync.ui.screens.AppsScreen
import dev.otherworld.othersync.ui.screens.DiagnosticsScreen
import dev.otherworld.othersync.ui.screens.FavoritesScreen
import dev.otherworld.othersync.ui.screens.FilesScreen
import dev.otherworld.othersync.ui.screens.FolderPickerScreen
import dev.otherworld.othersync.ui.screens.HomeScreen
import dev.otherworld.othersync.ui.screens.LicencesScreen
import dev.otherworld.othersync.ui.screens.LocalFolderPickerScreen
import dev.otherworld.othersync.ui.screens.NotificationsScreen
import dev.otherworld.othersync.ui.screens.PermissionsScreen
import dev.otherworld.othersync.ui.screens.SearchScreen
import dev.otherworld.othersync.ui.screens.SettingsScreen
import dev.otherworld.othersync.ui.screens.ShareSheet
import dev.otherworld.othersync.ui.screens.SharedScreen
import dev.otherworld.othersync.ui.screens.VersionsSheet
import dev.otherworld.othersync.ui.screens.SignInScreen
import dev.otherworld.othersync.ui.screens.SupportScreen
import dev.otherworld.othersync.ui.screens.TrashScreen

@Composable
fun OtherSyncNav(vm: OtherSyncViewModel, supporterVm: SupporterViewModel) {
    val state by vm.state.collectAsStateWithLifecycle()
    val supporter by supporterVm.ui.collectAsStateWithLifecycle()
    val host = LocalOtherSyncHost.current
    val snackbarHostState = remember { SnackbarHostState() }

    val message = state.message
    LaunchedEffect(message) {
        if (message == null) return@LaunchedEffect
        if (message.isNotBlank()) {
            // Suspends until the snackbar is dismissed or a newer message replaces
            // it (this effect restarts and cancels the previous show).
            snackbarHostState.showSnackbar(message)
        }
        vm.consumeMessage()
    }

    // Back unwinds the add-a-folder flow one step at a time
    // (local picker -> confirm -> remote picker -> home) and otherwise returns
    // to Home; on Home itself it falls through to the system (leaves the app).
    val inFileSubfolder = state.route == Route.HOME &&
        state.tab == Tab.FILES &&
        state.filesPath.trim().trim('/').isNotEmpty()

    BackHandler(
        enabled = state.route == Route.FOLDERS ||
            state.route == Route.ADD_FOLDER ||
            state.route == Route.LOCAL_PICKER ||
            state.route == Route.DIAGNOSTICS ||
            state.route == Route.TRASH ||
            state.route == Route.FAVORITES ||
            state.route == Route.SHARED ||
            state.route == Route.SEARCH ||
            state.route == Route.NOTIFICATIONS ||
            state.route == Route.SETTINGS ||
            state.route == Route.SUPPORT ||
            state.route == Route.LICENCES ||
            inFileSubfolder
    ) {
        when {
            state.route == Route.LOCAL_PICKER -> vm.navigate(Route.ADD_FOLDER)
            state.route == Route.ADD_FOLDER -> vm.navigate(Route.FOLDERS)
            state.route == Route.SUPPORT -> vm.navigate(state.supportReturn)
            state.route == Route.LICENCES -> vm.navigate(Route.SETTINGS)
            // Inside the browser, back walks up the tree rather than leaving.
            inFileSubfolder -> vm.filesUp()
            else -> vm.navigate(Route.HOME)
        }
    }

    // Refresh whenever the Support screen opens or the app comes back to it:
    // the user is looking, so ask. Buying, switching and cancelling all
    // happen in the browser, and coming back from there is a resume, not a
    // route change.
    LifecycleResumeEffect(state.route) {
        if (state.route == Route.SUPPORT) supporterVm.refresh()
        onPauseOrDispose { }
    }

    LaunchedEffect(state.route, state.account) {
        if (state.route == Route.HOME && state.account != null) supporterVm.noteHomeSeen()
    }

    Scaffold(
        // The individual screens own their window insets (they carry their own
        // top bars), so this outer Scaffold consumes none of them.
        contentWindowInsets = WindowInsets(0, 0, 0, 0),
        snackbarHost = {
            SnackbarHost(
                hostState = snackbarHostState,
                modifier = Modifier
                    .navigationBarsPadding()
                    .imePadding(),
            )
        },
    ) { innerPadding ->
        Box(
            modifier = Modifier
                .fillMaxSize()
                .padding(innerPadding)
        ) {
            when (state.route) {
                Route.LOADING -> Box(
                    modifier = Modifier.fillMaxSize(),
                    contentAlignment = Alignment.Center,
                ) {
                    CircularProgressIndicator()
                }

                Route.SIGN_IN -> SignInScreen(
                    serverUrl = state.serverUrlInput,
                    signingIn = state.signingIn,
                    error = state.signInError,
                    onServerUrlChange = { value -> vm.onServerUrlChange(value) },
                    onSignIn = { vm.signIn { url -> host.openUrl(url) } },
                    onCancel = { vm.cancelSignIn() },
                )

                Route.PERMISSIONS -> PermissionsScreen(
                    hasAllFiles = state.hasAllFiles,
                    hasNotifications = state.hasNotifications,
                    ignoringBattery = state.ignoringBattery,
                    onGrantAllFiles = { host.openAllFilesSettings() },
                    onGrantNotifications = { host.requestNotificationPermission() },
                    onGrantBattery = { host.openBatteryExemptionSettings() },
                    onContinue = { vm.onPermissionsContinue() },
                )

                Route.HOME -> TabHost(
                    tab = state.tab,
                    onSelectTab = { tab -> vm.selectTab(tab) },
                    syncing = state.progress?.active == true,
                ) {
                    when (state.tab) {
                        Tab.FILES -> FilesScreen(
                            path = state.filesPath,
                            rows = state.files,
                            loading = state.filesLoading,
                            error = state.filesError,
                            onOpenFolder = { p -> vm.browseFiles(p) },
                            onOpenFile = { row ->
                                vm.openFile(row) { uri, mime -> host.openFile(uri, mime) }
                            },
                            onUp = { vm.filesUp() },
                            onRefresh = { vm.refreshFiles() },
                            busy = state.busy,
                            onCreateFolder = { name -> vm.createFolder(name) },
                            onRename = { row, name -> vm.renameEntry(row, name) },
                            onDelete = { row -> vm.deleteEntry(row) },
                            onUpload = { host.pickFileToUpload() },
                            onToggleFavorite = { row -> vm.toggleFavorite(row) },
                            onOpenVersions = { row -> vm.openVersions(row) },
                            onShare = { row -> vm.openShareSheet(row) },
                            onOpenFavorites = { vm.openFavorites() },
                            onOpenShared = { vm.openShares() },
                            onOpenSearch = { vm.openSearch() },
                            onOpenNotifications = { vm.openNotifications() },
                            notificationCount = state.notificationCount,
                            onOpenTrash = { vm.openTrash() },
                            onOpenSettings = { vm.openSettings() },
                            onOpenDiagnostics = { vm.navigate(Route.DIAGNOSTICS) },
                        )

                        Tab.SYNC -> HomeScreen(
                            status = state.status,
                            progress = state.progress,
                            paused = state.paused,
                            running = state.running,
                            pairs = state.pairs,
                            frozen = state.frozen,
                            failing = state.failing,
                            quota = state.quota,
                            lastSynced = state.lastSynced,
                            lastSyncAt = state.lastSyncAt,
                            busy = state.busy,
                            onSyncNow = { vm.syncNow() },
                            onTogglePause = { vm.togglePause() },
                            onAddFolder = { vm.openFolders() },
                            onRemoveFolder = { remoteRoot -> vm.removeFolder(remoteRoot, false) },
                            onOpenApps = { vm.selectTab(Tab.APPS) },
                            onOpenSettings = { vm.openSettings() },
                            onOpenDiagnostics = { vm.navigate(Route.DIAGNOSTICS) },
                            onOpenNotifications = { vm.openNotifications() },
                            notificationCount = state.notificationCount,
                            onResumeFrozen = { dir -> vm.resumeFrozen(dir) },
                            showSupportNudge = shouldShowNudge(
                                now = System.currentTimeMillis(),
                                firstSeenAt = supporter.firstSeenAt,
                                lastSyncAt = state.lastSyncAt,
                                failingCount = state.failing.size,
                                frozenCount = state.frozen.size,
                                tier = supporter.tier,
                                retired = supporter.nudgeRetired,
                            ),
                            onSupport = {
                                supporterVm.retireNudge()
                                vm.openSupport(Route.HOME)
                            },
                            onDismissSupport = { supporterVm.retireNudge() },
                        )

                        Tab.APPS -> AppsScreen(
                            apps = state.apps,
                            // Hrefs arrive relative to the server root; resolve before opening.
                            onOpen = { app -> host.openUrl(absoluteUrl(state.serverUrl, app.href)) },
                            onBack = null, // a tab, not a pushed screen
                            onOpenNotifications = { vm.openNotifications() },
                            notificationCount = state.notificationCount,
                            onOpenSettings = { vm.openSettings() },
                            onOpenDiagnostics = { vm.navigate(Route.DIAGNOSTICS) },
                        )
                    }
                }

                Route.FOLDERS -> FolderPickerScreen(
                    path = state.browsePath,
                    entries = state.browseEntries,
                    loading = state.browseLoading,
                    onOpen = { path -> vm.browse(path) },
                    onUp = { vm.browseUp() },
                    onSelect = { path -> vm.selectRemoteFolder(path) },
                    onBack = { vm.navigate(Route.HOME) },
                )

                Route.ADD_FOLDER -> AddFolderScreen(
                    remoteRoot = state.pendingRemoteRoot,
                    localDir = state.pendingLocalDir,
                    busy = state.busy,
                    onChangeLocal = { vm.openLocalPicker() },
                    onConfirm = { vm.confirmAddFolder() },
                    onBack = { vm.navigate(Route.FOLDERS) },
                )

                Route.LOCAL_PICKER -> LocalFolderPickerScreen(
                    path = state.localPath,
                    dirs = state.localDirs,
                    canGoUp = state.localCanGoUp,
                    onOpen = { path -> vm.browseLocal(path) },
                    onUp = { vm.browseLocalUp() },
                    onCreateFolder = { name -> vm.createLocalFolder(name) },
                    onUse = { path -> vm.useLocalDir(path) },
                    onBack = { vm.navigate(Route.ADD_FOLDER) },
                )

                Route.NOTIFICATIONS -> NotificationsScreen(
                    items = state.notifications,
                    loading = state.notificationsLoading,
                    error = state.notificationsError,
                    busy = state.busy,
                    focusedId = state.focusedNotificationId,
                    onFocusShown = { vm.clearNotificationFocus() },
                    // A WEB action is a link to open, not a request to send
                    // (GitHub #20): sent as one it went nowhere, with the
                    // account's login attached for whatever host it named.
                    onRunAction = { action ->
                        if (action.type.equals("WEB", ignoreCase = true)) {
                            val url = absoluteUrl(state.serverUrl, action.link)
                            if (isWebLink(url)) host.openUrl(url)
                        } else {
                            vm.runNotificationAction(action)
                        }
                    },
                    // Notification links point into the web UI, so they open
                    // there rather than pretending the app can render them.
                    onOpenLink = { item ->
                        host.openUrl(absoluteUrl(state.serverUrl, item.link))
                    },
                    onDismiss = { item -> vm.dismissNotification(item) },
                    onDismissAll = { vm.dismissAllNotifications() },
                    onRefresh = { vm.loadNotifications() },
                    onBack = { vm.navigate(Route.HOME) },
                )

                Route.SEARCH -> SearchScreen(
                    term = state.searchTerm,
                    results = state.searchResults,
                    loading = state.searchLoading,
                    error = state.searchError,
                    hasSearched = state.searchRan,
                    truncated = state.searchTruncated,
                    onTermChange = { value -> vm.onSearchTermChange(value) },
                    onSubmit = { vm.runSearch() },
                    onOpen = { row ->
                        vm.openSearchHit(row) { uri, mime -> host.openFile(uri, mime) }
                    },
                    onBack = { vm.navigate(Route.HOME) },
                )

                Route.SHARED -> SharedScreen(
                    shares = state.shares,
                    loading = state.sharesLoading,
                    error = state.sharesError,
                    onOpenOwn = { share -> vm.openSharedPath(share) },
                    onCopyLink = { share -> host.copyToClipboard(share.url, "Link copied") },
                    onRefresh = { vm.loadShares() },
                    onBack = { vm.navigate(Route.HOME) },
                )

                Route.FAVORITES -> FavoritesScreen(
                    rows = state.favorites,
                    loading = state.favoritesLoading,
                    error = state.favoritesError,
                    busy = state.busy,
                    onOpen = { row ->
                        vm.openFavorite(row) { uri, mime -> host.openFile(uri, mime) }
                    },
                    onToggleFavorite = { row -> vm.toggleFavorite(row) },
                    onRefresh = { vm.loadFavorites() },
                    onBack = { vm.navigate(Route.HOME) },
                )

                Route.TRASH -> TrashScreen(
                    items = state.trash,
                    loading = state.trashLoading,
                    error = state.trashError,
                    busy = state.busy,
                    onRestore = { item -> vm.restoreTrashItem(item) },
                    onDeleteForever = { item -> vm.deleteTrashItemForever(item) },
                    onRefresh = { vm.loadTrash() },
                    onBack = { vm.navigate(Route.HOME) },
                )

                Route.SETTINGS -> SettingsScreen(
                    appearance = state.appearance,
                    serverAppearance = state.serverAppearance,
                    themeColor = state.themeColor,
                    accentSource = state.accentSource,
                    supporter = supporter,
                    onAppearanceChange = { pref -> vm.setAppearance(pref) },
                    onAccentSourceChange = { src -> vm.setAccentSource(src) },
                    onCustomAccent = { argb -> supporterVm.setCustomAccent(argb) },
                    onIconChange = { icon -> supporterVm.setIcon(icon) },
                    onAccentChange = { a -> supporterVm.setAccent(a) },
                    onOpenSupport = { vm.openSupport(Route.SETTINGS) },
                    onOpenLicences = { vm.navigate(Route.LICENCES) },
                    account = state.account,
                    onSignOut = { vm.signOut() },
                    onBack = { vm.navigate(Route.HOME) },
                )

                Route.SUPPORT -> SupportScreen(
                    tier = supporter.tier,
                    notice = supporter.notice,
                    onDismissNotice = { supporterVm.clearNotice() },
                    onOpenBusiness = { host.openUrl("https://www.othersync.com/business.html") },
                    onBack = { vm.navigate(state.supportReturn) },
                ) {
                    SupportActions(Supporter.repository)
                }

                Route.LICENCES -> LicencesScreen(onBack = { vm.navigate(Route.SETTINGS) })

                Route.DIAGNOSTICS -> DiagnosticsScreen(
                    diagnostics = state.diagnostics,
                    onRefresh = { vm.loadDiagnostics() },
                    onBack = { vm.navigate(Route.HOME) },
                )
            }

            // Sits above the route, not inside it: version history is about one
            // row, and reaching it should not cost the user their place.
            state.sharingRow?.let { row ->
                ShareSheet(
                    row = row,
                    shares = state.rowShares,
                    loading = state.rowSharesLoading,
                    error = state.rowSharesError,
                    actionError = state.sheetError,
                    busy = state.busy,
                    onCreateLink = { pw, exp -> vm.createPublicLink(pw, exp) },
                    onShareWithUser = { user -> vm.createUserShare(user) },
                    onRevoke = { share -> vm.revokeShare(share) },
                    onCopyLink = { share -> host.copyToClipboard(share.url, "Link copied") },
                    onDismiss = { vm.closeShareSheet() },
                )
            }

            state.versionsFor?.let { row ->
                VersionsSheet(
                    row = row,
                    versions = state.versions,
                    loading = state.versionsLoading,
                    error = state.versionsError,
                    actionError = state.sheetError,
                    busy = state.busy,
                    onRestore = { version -> vm.restoreVersion(version) },
                    onDismiss = { vm.closeVersions() },
                )
            }
        }
    }
}
