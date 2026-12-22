//! Attachments supplied as bytes or constructed from contact details.

use base64::Engine as _;
use base64::engine::general_purpose::STANDARD;
use matrix_sdk::Room;
use matrix_sdk::attachment::{AttachmentConfig, AttachmentInfo, BaseFileInfo};
use matrix_sdk::ruma::UInt;
use matrix_sdk::ruma::events::room::message::TextMessageEventContent;
use rmcp::{ErrorData, schemars};
use serde::Deserialize;

#[derive(Debug, Deserialize, schemars::JsonSchema)]
pub struct SendFileBytesParams {
    /// Matrix room ID, for example `!abc:example.com`.
    pub room_id: String,
    /// Optional caption alongside the attachment.
    pub caption: Option<String>,
    #[serde(flatten)]
    pub source: FileBytes,
}

#[derive(Debug, Deserialize, schemars::JsonSchema)]
pub struct FileBytes {
    /// Attachment filename, including its extension, without a directory path.
    filename: String,
    /// Standard padded base64 of the file bytes, without whitespace or a data URL prefix.
    body_base64: String,
    /// MIME type, for example application/pdf. Defaults to application/octet-stream.
    mime_type: Option<String>,
}

#[derive(Debug, Deserialize, schemars::JsonSchema)]
pub struct SendContactParams {
    /// Matrix room ID, for example `!abc:example.com`.
    pub room_id: String,
    /// Optional caption alongside the contact card.
    pub caption: Option<String>,
    #[serde(flatten)]
    pub contact: ContactCard,
}

#[derive(Debug, Deserialize, schemars::JsonSchema)]
pub struct ContactCard {
    /// Full name as it should appear in the recipient's contacts.
    display_name: String,
    /// Given name, when known.
    given_name: Option<String>,
    /// Family name, when known.
    family_name: Option<String>,
    /// Phone numbers to include in the card.
    #[serde(default)]
    phone_numbers: Vec<String>,
    /// Email addresses to include in the card.
    #[serde(default)]
    emails: Vec<String>,
}

pub struct Attachment {
    filename: String,
    mime_type: mime::Mime,
    bytes: Vec<u8>,
}

impl Attachment {
    pub fn from_base64(source: FileBytes, max_bytes: usize) -> Result<Self, ErrorData> {
        let filename = source.filename;
        if filename.trim().is_empty()
            || matches!(filename.as_str(), "." | "..")
            || filename.contains(['/', '\\'])
            || filename.chars().any(char::is_control)
        {
            return Err(ErrorData::invalid_params(
                "expected a file name without a path",
                None,
            ));
        }
        let mime_type = source
            .mime_type
            .as_deref()
            .map(str::parse)
            .transpose()
            .map_err(|_| ErrorData::invalid_params("invalid mime_type", None))?
            .unwrap_or(mime::APPLICATION_OCTET_STREAM);
        if source.body_base64.len() > max_bytes.div_ceil(3).saturating_mul(4) {
            return Err(ErrorData::invalid_params(
                "attachment exceeds upload limit",
                None,
            ));
        }
        let bytes = STANDARD
            .decode(source.body_base64)
            .map_err(|_| ErrorData::invalid_params("invalid padded base64 in body_base64", None))?;
        if bytes.is_empty() {
            return Err(ErrorData::invalid_params("attachment is empty", None));
        }
        Ok(Self {
            filename,
            mime_type,
            bytes,
        })
    }

    pub fn from_contact(contact: &ContactCard) -> Result<Self, ErrorData> {
        let name = contact.display_name.trim();
        if name.is_empty() {
            return Err(ErrorData::invalid_params("display_name is required", None));
        }
        let mut filename: String = name
            .chars()
            .map(|ch| {
                if ch.is_control() || matches!(ch, '/' | '\\') {
                    '_'
                } else {
                    ch
                }
            })
            .take(80)
            .collect();
        filename.push_str(".vcf");

        let mut vcard = String::from("BEGIN:VCARD\r\nVERSION:3.0\r\n");
        let family = contact.family_name.as_deref().unwrap_or_default();
        let given = contact.given_name.as_deref().unwrap_or_default();
        let given = if family.is_empty() && given.is_empty() {
            name
        } else {
            given
        };
        vcard_line(&mut vcard, "FN", &escape_vcard(name));
        vcard_line(
            &mut vcard,
            "N",
            &format!("{};{};;;", escape_vcard(family), escape_vcard(given)),
        );
        for (property, values) in [("TEL", &contact.phone_numbers), ("EMAIL", &contact.emails)] {
            for value in values
                .iter()
                .map(|value| value.trim())
                .filter(|value| !value.is_empty())
            {
                vcard_line(&mut vcard, property, &escape_vcard(value));
            }
        }
        vcard.push_str("END:VCARD\r\n");
        let mime_type = "text/vcard"
            .parse()
            .map_err(|_| ErrorData::internal_error("invalid vCard MIME type", None))?;
        Ok(Self {
            filename,
            mime_type,
            bytes: vcard.into_bytes(),
        })
    }

    pub const fn len(&self) -> usize {
        self.bytes.len()
    }

    pub async fn send(self, room: &Room, caption: Option<String>) -> Result<String, ErrorData> {
        let config = AttachmentConfig::new()
            .caption(caption.map(TextMessageEventContent::plain))
            .info(AttachmentInfo::File(BaseFileInfo {
                size: UInt::try_from(self.bytes.len()).ok(),
            }));
        let response = room
            .send_attachment(self.filename, &self.mime_type, self.bytes, config)
            .await
            .map_err(|e| ErrorData::internal_error(format!("room.send_attachment: {e}"), None))?;
        Ok(response.event_id.to_string())
    }
}

fn escape_vcard(value: &str) -> String {
    value
        .replace('\\', "\\\\")
        .replace("\r\n", "\n")
        .replace(['\r', '\n'], "\\n")
        .replace(';', "\\;")
        .replace(',', "\\,")
}

fn vcard_line(output: &mut String, property: &str, value: &str) {
    output.push_str(property);
    output.push(':');
    let mut width = property.len() + 1;
    for ch in value.chars() {
        if width + ch.len_utf8() > 75 {
            output.push_str("\r\n ");
            width = 1;
        }
        output.push(ch);
        width += ch.len_utf8();
    }
    output.push_str("\r\n");
}

#[cfg(test)]
#[allow(clippy::unwrap_used)]
mod tests {
    use super::*;
    use matrix_sdk::SessionMeta;
    use matrix_sdk::authentication::{SessionTokens, matrix::MatrixSession};
    use matrix_sdk::config::SyncSettings;
    use matrix_sdk::ruma::{api::MatrixVersion, room_id, user_id};
    use matrix_sdk::store::RoomLoadSettings;
    use serde_json::json;
    use wiremock::matchers::{body_bytes, header, method, path, path_regex};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    async fn joined_room(server: &MockServer) -> Room {
        let room_id = room_id!("!test:example.org");
        Mock::given(method("GET"))
            .and(path("/_matrix/client/v3/sync"))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "next_batch": "batch",
                "rooms": {"join": {room_id.as_str(): {}}}
            })))
            .mount(server)
            .await;
        Mock::given(method("GET"))
            .and(path_regex("/state/m\\.room\\.encryption/?$"))
            .respond_with(ResponseTemplate::new(404).set_body_json(json!({
                "errcode": "M_NOT_FOUND",
                "error": "Room is unencrypted"
            })))
            .mount(server)
            .await;
        Mock::given(method("GET"))
            .and(path("/_matrix/client/v1/media/config"))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({"m.upload.size": 1024})))
            .mount(server)
            .await;
        Mock::given(method("PUT"))
            .and(path_regex("/send/m\\.room\\.message/"))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({"event_id": "$sent"})))
            .expect(2)
            .mount(server)
            .await;
        let client = matrix_sdk::Client::builder()
            .homeserver_url(server.uri())
            .server_versions([MatrixVersion::V1_11])
            .build()
            .await
            .unwrap();
        client
            .matrix_auth()
            .restore_session(
                MatrixSession {
                    meta: SessionMeta {
                        user_id: user_id!("@sender:example.org").to_owned(),
                        device_id: "TEST".into(),
                    },
                    tokens: SessionTokens {
                        access_token: "mock-token".into(),
                        refresh_token: None,
                    },
                },
                RoomLoadSettings::default(),
            )
            .await
            .unwrap();
        client.sync_once(SyncSettings::default()).await.unwrap();
        client.get_room(room_id).unwrap()
    }

    #[tokio::test]
    async fn pdf_and_contact_are_uploaded_and_sent_as_matrix_file_events() {
        let server = MockServer::start().await;
        let room = joined_room(&server).await;
        let pdf_bytes = b"%PDF-1.7\n\xff\0\n%%EOF";
        let pdf = Attachment::from_base64(
            FileBytes {
                filename: "report.pdf".into(),
                body_base64: STANDARD.encode(pdf_bytes),
                mime_type: Some("application/pdf".into()),
            },
            1024,
        )
        .unwrap();
        let contact = Attachment::from_contact(&ContactCard {
            display_name: "Müller, Ada".into(),
            given_name: Some("Ada".into()),
            family_name: Some("Müller".into()),
            phone_numbers: vec!["+43 555 0100".into()],
            emails: vec!["ada@example.org".into()],
        })
        .unwrap();
        let card_bytes = concat!(
            "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Müller\\, Ada\r\nN:Müller;Ada;;;\r\n",
            "TEL:+43 555 0100\r\nEMAIL:ada@example.org\r\nEND:VCARD\r\n"
        );
        for (attachment, bytes, mime_type, filename) in [
            (pdf, pdf_bytes.as_slice(), "application/pdf", "report.pdf"),
            (
                contact,
                card_bytes.as_bytes(),
                "text/vcard",
                "Müller, Ada.vcf",
            ),
        ] {
            let _upload = Mock::given(method("POST"))
                .and(path("/_matrix/media/v3/upload"))
                .and(header("content-type", mime_type))
                .and(body_bytes(bytes.to_vec()))
                .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                    "content_uri": "mxc://example.org/attachment"
                })))
                .expect(1)
                .mount_as_scoped(&server)
                .await;
            let result = attachment.send(&room, None).await;
            let requests = server.received_requests().await.unwrap();
            assert_eq!(
                result.as_deref().ok(),
                Some("$sent"),
                "{result:?}. Requests: {:?}",
                requests
                    .iter()
                    .map(|request| request.url.path())
                    .collect::<Vec<_>>(),
            );
            let event: serde_json::Value = requests
                .iter()
                .rev()
                .find(|request| request.url.path().contains("/send/m.room.message/"))
                .unwrap()
                .body_json()
                .unwrap();
            assert_eq!(event["msgtype"], "m.file");
            assert_eq!(event["body"], filename);
            assert_eq!(event["url"], "mxc://example.org/attachment");
            assert_eq!(event["info"]["mimetype"], mime_type);
            assert_eq!(event["info"]["size"], bytes.len());
        }
    }

    #[test]
    fn vcard_folds_utf8_and_escapes_physical_newlines() {
        let value = format!("{}\\;\r\nFN:Injected", "é".repeat(40));
        let mut card = String::new();
        vcard_line(&mut card, "FN", &escape_vcard(&value));
        assert!(card.split("\r\n").all(|line| line.len() <= 75));
        assert_eq!(
            card.replace("\r\n ", ""),
            format!("FN:{}\\\\\\;\\nFN:Injected\r\n", "é".repeat(40))
        );
    }
}
