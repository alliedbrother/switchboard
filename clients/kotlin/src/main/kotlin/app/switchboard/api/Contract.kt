// Generated from api/openapi.yaml by cmd/genclient. Do not edit.
package app.switchboard.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

@Serializable
data class Status(
    @SerialName("status") val status: String,
)

@Serializable
data class PairingCode(
    @SerialName("code") val code: String,
    @SerialName("expires_at") val expiresAt: String,
)

@Serializable
data class PairRequest(
    @SerialName("code") val code: String,
    @SerialName("device_name") val deviceName: String? = null,
)

@Serializable
data class PairResponse(
    @SerialName("token") val token: String,
)

@Serializable
data class Device(
    @SerialName("id") val id: Long,
    @SerialName("name") val name: String,
    @SerialName("created_at") val createdAt: String,
    @SerialName("revoked") val revoked: Boolean,
)

@Serializable
data class DeviceList(
    @SerialName("devices") val devices: List<Device>,
)

@Serializable
data class Capabilities(
    @SerialName("read_only") val readOnly: Boolean,
    @SerialName("send") val send: Boolean,
    @SerialName("realtime") val realtime: Boolean,
)

@Serializable
data class Account(
    @SerialName("id") val id: String,
    @SerialName("name") val name: String,
    @SerialName("kind") val kind: String,
    @SerialName("addr") val addr: String,
    @SerialName("security") val security: String,
    @SerialName("user") val user: String,
    @SerialName("folders") val folders: List<String>,
    @SerialName("last_sync_at") val lastSyncAt: String,
    @SerialName("last_error") val lastError: String,
    @SerialName("capabilities") val capabilities: Capabilities,
)

@Serializable
data class AccountList(
    @SerialName("accounts") val accounts: List<Account>,
)

@Serializable
data class AddAccountRequest(
    @SerialName("name") val name: String,
    @SerialName("addr") val addr: String,
    @SerialName("security") val security: String? = null,
    @SerialName("user") val user: String,
    @SerialName("password") val password: String,
    @SerialName("folders") val folders: List<String>? = null,
)

@Serializable
data class Conversation(
    @SerialName("id") val id: String,
    @SerialName("account") val account: String,
    @SerialName("account_id") val accountId: String,
    @SerialName("subject") val subject: String,
    @SerialName("participants") val participants: List<String>,
    @SerialName("last_from") val lastFrom: String,
    @SerialName("last_at") val lastAt: String,
    @SerialName("message_count") val messageCount: Long,
    @SerialName("snippet") val snippet: String,
)

@Serializable
data class ConversationList(
    @SerialName("conversations") val conversations: List<Conversation>,
)

@Serializable
data class Message(
    @SerialName("id") val id: Long,
    @SerialName("from") val from: String,
    @SerialName("from_addr") val fromAddr: String,
    @SerialName("sent_at") val sentAt: String,
    @SerialName("subject") val subject: String,
    @SerialName("body") val body: String,
)

@Serializable
data class MessageList(
    @SerialName("messages") val messages: List<Message>,
)

@Serializable
data class SearchResult(
    @SerialName("conversation") val conversation: Conversation,
    @SerialName("snippet") val snippet: String,
)

@Serializable
data class SearchResponse(
    @SerialName("results") val results: List<SearchResult>,
)

enum class Auth { NONE, DEVICE, ADMIN }

data class Operation(val id: String, val method: String, val path: String, val auth: Auth, val success: Int)

object Operations {
    val healthz = Operation("healthz", "GET", "/healthz", Auth.NONE, 200)
    val createPairingCode = Operation("createPairingCode", "POST", "/v1/pairing-codes", Auth.ADMIN, 200)
    val pair = Operation("pair", "POST", "/v1/pair", Auth.NONE, 200)
    val listDevices = Operation("listDevices", "GET", "/v1/devices", Auth.ADMIN, 200)
    val revokeDevice = Operation("revokeDevice", "DELETE", "/v1/devices/{id}", Auth.ADMIN, 200)
    val revokeCurrentDevice = Operation("revokeCurrentDevice", "DELETE", "/v1/devices/current", Auth.DEVICE, 200)
    val listAccounts = Operation("listAccounts", "GET", "/v1/accounts", Auth.DEVICE, 200)
    val addAccount = Operation("addAccount", "POST", "/v1/accounts", Auth.DEVICE, 201)
    val removeAccount = Operation("removeAccount", "DELETE", "/v1/accounts/{id}", Auth.DEVICE, 200)
    val listConversations = Operation("listConversations", "GET", "/v1/conversations", Auth.DEVICE, 200)
    val listMessages = Operation("listMessages", "GET", "/v1/conversations/{id}/messages", Auth.DEVICE, 200)
    val search = Operation("search", "GET", "/v1/search", Auth.DEVICE, 200)
    val sync = Operation("sync", "POST", "/v1/sync", Auth.DEVICE, 200)

    val all = listOf(healthz, createPairingCode, pair, listDevices, revokeDevice, revokeCurrentDevice, listAccounts, addAccount, removeAccount, listConversations, listMessages, search, sync)
}
