package app.switchboard.api

import java.io.File
import java.net.URI
import java.net.URLEncoder
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertTrue
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

// Intent (finding "kotlin-contract-execution"): the generated Kotlin client decodes the documented payloads
// and sends every operation to its documented method, path and credential. It runs on the CI runner with no
// Android app or emulator; the hub is the disposable testhub (fixture mail, loopback only).

private val strict = Json { ignoreUnknownKeys = false }

private fun fixture(name: String) =
    File("../../apps/Tests/SwitchboardKitTests/Fixtures/$name.json").readText()

class PayloadTest {
    @Test fun decodesTheDocumentedPayloads() {
        val conversations = strict.decodeFromString<ConversationList>(fixture("conversations"))
        assertEquals(4, conversations.conversations.size)
        assertTrue(conversations.conversations.any { it.subject.startsWith("Lease renewal") })
        assertTrue(strict.decodeFromString<AccountList>(fixture("accounts")).accounts.single().capabilities.readOnly)
        assertTrue(strict.decodeFromString<MessageList>(fixture("messages")).messages.isNotEmpty())
        assertTrue(strict.decodeFromString<SearchResponse>(fixture("search")).results.all { it.snippet.isNotEmpty() })
    }

    @Test fun encodesRequestsWithTheDocumentedNames() {
        val body = strict.encodeToString(PairRequest(code = "ABCDE", deviceName = "Pixel"))
        assertEquals("ABCDE", strict.parseToJsonElement(body).jsonObject["code"]?.jsonPrimitive?.content)
        assertEquals("Pixel", strict.parseToJsonElement(body).jsonObject["device_name"]?.jsonPrimitive?.content)
    }

    @Test fun aPayloadMissingARequiredFieldIsRefused() {
        val broken = """{"conversations":[{"id":"x"}]}"""
        val failed = runCatching { strict.decodeFromString<ConversationList>(broken) }.isFailure
        assertTrue(failed, "a client that cannot decode the documented payload must fail")
    }
}

class JourneyTest {
    private val http = HttpClient.newHttpClient()

    /** Sends an operation exactly as the table describes it: its method, its path and its credential. */
    private fun call(
        op: Operation, token: String?, pathId: String? = null, query: Map<String, String> = emptyMap(), body: String? = null,
    ): HttpResponse<String> {
        var path = op.path
        if (pathId != null) path = path.replace(Regex("\\{[a-z]+}"), pathId)
        val qs = if (query.isEmpty()) "" else "?" + query.entries.joinToString("&") { "${it.key}=" + URLEncoder.encode(it.value, "UTF-8") }
        val b = HttpRequest.newBuilder(URI.create(hub + path + qs))
            .method(op.method, if (body == null) HttpRequest.BodyPublishers.noBody() else HttpRequest.BodyPublishers.ofString(body))
        if (body != null) b.header("Content-Type", "application/json")
        if (token != null) b.header("Authorization", "Bearer $token")
        return http.send(b.build(), HttpResponse.BodyHandlers.ofString())
    }

    private lateinit var hub: String

    @Test fun everyOperationReachesItsRouteWithItsCredential() {
        val bin = System.getenv("SWITCHBOARD_TESTHUB").orEmpty()
        assertTrue(File(bin).canExecute(), "SWITCHBOARD_TESTHUB must name the built testhub binary; this journey fails, never skips, without it")
        val proc = ProcessBuilder(bin).redirectError(ProcessBuilder.Redirect.INHERIT).start()
        try {
            val info = strict.parseToJsonElement(proc.inputStream.bufferedReader().readLine()).jsonObject
            fun field(n: String) = info.getValue(n).jsonPrimitive.content
            hub = field("hub_url")

            assertEquals(Operations.healthz.success, call(Operations.healthz, null).statusCode())

            // Pairing is the one operation that mints a credential.
            val paired = call(Operations.pair, null, body = strict.encodeToString(PairRequest(field("pairing_code"), "Kotlin contract test")))
            assertEquals(Operations.pair.success, paired.statusCode())
            val token = strict.decodeFromString<PairResponse>(paired.body()).token
            assertTrue(token.isNotEmpty())

            val admin = field("admin_token")

            // The credential each operation takes, written out here independently of the generated table.
            val expected = mapOf(
                "healthz" to Auth.NONE, "pair" to Auth.NONE,
                "createPairingCode" to Auth.ADMIN, "listDevices" to Auth.ADMIN, "revokeDevice" to Auth.ADMIN,
                "revokeCurrentDevice" to Auth.DEVICE, "listAccounts" to Auth.DEVICE, "addAccount" to Auth.DEVICE,
                "removeAccount" to Auth.DEVICE, "listConversations" to Auth.DEVICE, "listMessages" to Auth.DEVICE,
                "search" to Auth.DEVICE, "sync" to Auth.DEVICE,
            )
            assertEquals(expected.keys, Operations.all.map { it.id }.toSet(), "the table lists exactly the documented operations")
            for (op in Operations.all) assertEquals(expected.getValue(op.id), op.auth, "${op.id} credential class")

            // A request carries the credential of its class: the device token for DEVICE, the admin token for ADMIN.
            fun tokenFor(op: Operation, device: String): String? = when (expected.getValue(op.id)) {
                Auth.NONE -> null
                Auth.DEVICE -> device
                Auth.ADMIN -> admin
            }
            fun wrongTokensFor(op: Operation, device: String): List<String?> = when (expected.getValue(op.id)) {
                Auth.NONE -> emptyList()
                Auth.DEVICE -> listOf(null, admin, "not-a-token")
                Auth.ADMIN -> listOf(null, device, "not-a-token")
            }

            // Every protected operation refuses every credential of another class (the path id is a stand-in
            // for operations that name one: the refusal comes before the route looks anything up).
            for (op in Operations.all) for (wrong in wrongTokensFor(op, token)) {
                assertEquals(401, call(op, wrong, pathId = "1", query = mapOf("q" to "x")).statusCode(), "${op.id} with ${wrong ?: "no token"}")
            }

            // Admin operations succeed with the admin token.
            val code = call(Operations.createPairingCode, tokenFor(Operations.createPairingCode, token))
            assertEquals(Operations.createPairingCode.success, code.statusCode(), code.body())
            val secondCode = strict.parseToJsonElement(code.body()).jsonObject.getValue("code").jsonPrimitive.content
            val second = call(Operations.pair, null, body = strict.encodeToString(PairRequest(secondCode, "Second device")))
            assertEquals(Operations.pair.success, second.statusCode())
            val secondToken = strict.decodeFromString<PairResponse>(second.body()).token
            val devices = call(Operations.listDevices, tokenFor(Operations.listDevices, token))
            assertEquals(Operations.listDevices.success, devices.statusCode())
            val secondId = strict.parseToJsonElement(devices.body()).jsonObject.getValue("devices").jsonArray
                .map { it.jsonObject }.single { it.getValue("name").jsonPrimitive.content == "Second device" }
                .getValue("id").jsonPrimitive.content
            assertEquals(Operations.revokeDevice.success, call(Operations.revokeDevice, tokenFor(Operations.revokeDevice, token), pathId = secondId).statusCode())
            assertEquals(401, call(Operations.listAccounts, secondToken).statusCode(), "a device revoked by the admin")

            val add = call(Operations.addAccount, token, body = strict.encodeToString(AddAccountRequest(
                name = "Kotlin mailbox", addr = field("imap_addr"), security = "none", user = field("imap_user"), password = field("imap_password"))))
            assertEquals(Operations.addAccount.success, add.statusCode(), add.body())
            val account = strict.decodeFromString<Account>(add.body())
            assertTrue(account.capabilities.readOnly)

            val accounts = call(Operations.listAccounts, token)
            assertEquals(Operations.listAccounts.success, accounts.statusCode())
            assertEquals(listOf(account.id), strict.decodeFromString<AccountList>(accounts.body()).accounts.map { it.id })

            val list = call(Operations.listConversations, token)
            assertEquals(Operations.listConversations.success, list.statusCode())
            val conversations = strict.decodeFromString<ConversationList>(list.body()).conversations
            assertEquals(4, conversations.size)
            val lease = assertNotNull(conversations.firstOrNull { it.subject.startsWith("Lease renewal") })

            val thread = call(Operations.listMessages, token, pathId = lease.id)
            assertEquals(Operations.listMessages.success, thread.statusCode())
            assertEquals(3, strict.decodeFromString<MessageList>(thread.body()).messages.size)

            val found = call(Operations.search, token, query = mapOf("q" to "quokka"))
            assertEquals(Operations.search.success, found.statusCode())
            assertTrue(strict.decodeFromString<SearchResponse>(found.body()).results.single().snippet.contains("quokka"))

            assertEquals(Operations.sync.success, call(Operations.sync, token).statusCode())
            assertEquals(Operations.removeAccount.success, call(Operations.removeAccount, token, pathId = account.id).statusCode())
            assertEquals(Operations.revokeCurrentDevice.success, call(Operations.revokeCurrentDevice, token).statusCode())
            assertEquals(401, call(Operations.listConversations, token).statusCode(), "a revoked device's token")
        } finally {
            proc.outputStream.close() // closing stdin is how testhub is told to stop
            proc.waitFor()
        }
    }
}
