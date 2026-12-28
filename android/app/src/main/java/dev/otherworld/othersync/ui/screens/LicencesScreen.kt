/*
 * LicencesScreen.kt — the licences of the open source software in the app, from
 * the asset that tools/notices writes.
 */
package dev.otherworld.othersync.ui.screens

import android.content.Context
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.produceState
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun LicencesScreen(onBack: () -> Unit) {
    val context = LocalContext.current
    val paragraphs by produceState(emptyList<String>()) {
        value = withContext(Dispatchers.IO) { noticeParagraphs(readNotices(context)) }
    }
    Scaffold(
        modifier = Modifier.fillMaxSize(),
        topBar = { OtherSyncTopBar(title = "Open source licences", onBack = onBack) },
    ) { inner ->
        SelectionContainer(modifier = Modifier.padding(inner)) {
            LazyColumn(
                modifier = Modifier.fillMaxSize(),
                contentPadding = PaddingValues(horizontal = 16.dp, vertical = 12.dp),
            ) {
                items(paragraphs) { paragraph ->
                    Text(
                        paragraph,
                        style = MaterialTheme.typography.bodySmall,
                        modifier = Modifier.padding(bottom = 12.dp),
                    )
                }
            }
        }
    }
}

private fun readNotices(context: Context): String =
    context.assets.open("third-party-notices.txt").bufferedReader().use { it.readText() }

/** One list row per paragraph, so the phone only lays out the ones on screen. */
internal fun noticeParagraphs(text: String): List<String> =
    text.split(Regex("\n{2,}"))
        .map { p -> p.lines().filterNot { it.length > 20 && it.all { c -> c == '=' } }.joinToString("\n").trim('\n') }
        .filter { it.isNotBlank() }
