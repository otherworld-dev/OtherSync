package dev.otherworld.othersync.ui

import dev.otherworld.othersync.ui.screens.noticeParagraphs
import java.io.File
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class LicencesScreenTest {
    @Test
    fun `rules are dropped and paragraphs kept whole`() {
        val rule = "=".repeat(72)
        assertEquals(
            listOf("Notices", "  a\n  b", "a\nhttps://a.example", "Text"),
            noticeParagraphs("Notices\n\n  a\n  b\n\n$rule\na\nhttps://a.example\n$rule\n\nText\n"),
        )
    }

    @Test
    fun `the shipped notices name the libraries in the app`() {
        val all = noticeParagraphs(File("src/main/assets/third-party-notices.txt").readText()).joinToString("\n\n")
        for (name in listOf("AndroidX", "OkHttp", "Public Suffix List", "modernc.org/sqlite", "mattn/go-sqlite3", "golang.org/x/mobile")) {
            assertTrue(name, all.contains(name))
        }
    }
}
