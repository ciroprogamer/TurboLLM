//! A typed chat's messages as OpenAI chat messages, the shape llama-server's chat endpoint reads.

use serde::Serialize;
use serde_json::Value;
use turbollm_engine::{ChatMessage, GenerateRequest, MessageContent, Role};

/// The request's messages, in order.
pub fn messages(request: &GenerateRequest) -> Value {
    let wire: Vec<WireMessage<'_>> = request.messages.iter().map(WireMessage::from).collect();
    serde_json::to_value(wire).expect("roles and text always serialise")
}

#[derive(Serialize)]
struct WireMessage<'a> {
    role: &'static str,
    content: WireContent<'a>,
}

#[derive(Serialize)]
#[serde(untagged)]
enum WireContent<'a> {
    Text(&'a str),
    Parts(Vec<TextPart<'a>>),
}

#[derive(Serialize)]
struct TextPart<'a> {
    #[serde(rename = "type")]
    kind: &'static str,
    text: &'a str,
}

impl<'a> From<&'a ChatMessage> for WireMessage<'a> {
    fn from(message: &'a ChatMessage) -> WireMessage<'a> {
        WireMessage {
            role: openai_role(message.role),
            content: WireContent::from(&message.content),
        }
    }
}

impl<'a> From<&'a MessageContent> for WireContent<'a> {
    fn from(content: &'a MessageContent) -> WireContent<'a> {
        match content {
            MessageContent::Text(text) => WireContent::Text(text),
            MessageContent::Parts(parts) => WireContent::Parts(
                parts
                    .iter()
                    .map(|text| TextPart { kind: "text", text })
                    .collect(),
            ),
        }
    }
}

fn openai_role(role: Role) -> &'static str {
    match role {
        Role::System => "system",
        Role::User => "user",
        Role::Assistant => "assistant",
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;
    use turbollm_engine::{ChatMessage, GenerationParams, MessageContent, Role};

    use super::*;

    #[test]
    fn a_text_chat_is_written_as_openai_messages() {
        let request = request(vec![
            text(Role::System, "Be brief."),
            text(Role::User, "Hi"),
            text(Role::Assistant, "Hello."),
        ]);

        assert_eq!(
            messages(&request),
            json!([
                {"role": "system", "content": "Be brief."},
                {"role": "user", "content": "Hi"},
                {"role": "assistant", "content": "Hello."},
            ])
        );
    }

    #[test]
    fn text_parts_are_written_as_typed_text_parts() {
        let parts = ChatMessage {
            role: Role::User,
            content: MessageContent::Parts(vec!["one".to_owned(), "two".to_owned()]),
        };

        assert_eq!(
            messages(&request(vec![parts])),
            json!([{"role": "user", "content": [
                {"type": "text", "text": "one"},
                {"type": "text", "text": "two"},
            ]}])
        );
    }

    #[test]
    fn text_is_carried_unchanged() {
        let request = request(vec![text(Role::User, "say \"é\"\n思😀")]);

        assert_eq!(messages(&request)[0]["content"], "say \"é\"\n思😀");
    }

    fn request(messages: Vec<ChatMessage>) -> GenerateRequest {
        GenerateRequest {
            messages,
            params: GenerationParams::default(),
        }
    }

    fn text(role: Role, text: &str) -> ChatMessage {
        ChatMessage {
            role,
            content: MessageContent::Text(text.to_owned()),
        }
    }
}
