//! What the user answered to a question of the agent.

use std::collections::BTreeMap;

use acp_client::schema as acp;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Asked {
    pub outcome: Outcome,
    pub answers: Vec<Answered>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Outcome {
    Answered,
    /// The user chose not to answer.
    Declined,
    /// Closed without an answer, which also stops the agent's call.
    Cancelled,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Answered {
    pub question: String,
    /// `None` when this one was left open.
    pub answer: Option<String>,
}

type Fields = BTreeMap<String, acp::ElicitationPropertySchema>;

/// The field for an answer in the user's own words to the question in field
/// `name`: `_custom` of Claude's adapter and our Codex bridges, `_other` of
/// Antigravity. The latter is a likely name in any form, so it must look
/// the part too.
pub fn own_words(name: &str, fields: &Fields) -> Option<String> {
    let custom = format!("{name}_custom");
    if fields.contains_key(&custom) {
        return Some(custom);
    }
    let other = format!("{name}_other");
    let text = matches!(fields.get(&other)?, acp::ElicitationPropertySchema::String(s)
        if s.one_of.is_none() && s.enum_values.is_none());
    let picked = fields.get(name).is_some_and(|question| {
        has_choices(question) || matches!(question, acp::ElicitationPropertySchema::Array(_))
    });
    (text && picked).then_some(other)
}

/// The field takes the user's own words for another one.
pub fn is_own_words(name: &str, fields: &Fields) -> bool {
    ["_custom", "_other"].iter().any(|suffix| {
        name.strip_suffix(suffix).is_some_and(|question| {
            fields.contains_key(question) && own_words(question, fields).as_deref() == Some(name)
        })
    })
}

/// The message only says that there are questions, not what they are.
pub fn announces(message: &str) -> bool {
    let message = message.trim().trim_end_matches(['.', ':']).to_lowercase();
    message.is_empty()
        || message == "please answer these questions"
        || message
            .strip_prefix("the agent has ")
            .and_then(|rest| rest.split_once(' '))
            .is_some_and(|(_, what)| matches!(what, "question" | "questions"))
}

impl Asked {
    pub(crate) fn new(
        message: &str,
        schema: &acp::ElicitationSchema,
        action: &acp::ElicitationAction,
    ) -> Self {
        let (outcome, content) = match action {
            acp::ElicitationAction::Accept(accept) => (Outcome::Answered, accept.content.as_ref()),
            acp::ElicitationAction::Decline => (Outcome::Declined, None),
            _ => (Outcome::Cancelled, None),
        };
        let properties = &schema.properties;
        let mut fields: Vec<_> = properties
            .iter()
            .filter(|(name, _)| !is_own_words(name, properties))
            .collect();
        fields.sort_by_key(|(name, _)| place(name));
        let single = fields.len() == 1;
        let answers = fields
            .into_iter()
            .map(|(name, property)| Answered {
                question: match describe(property) {
                    _ if single && !announces(message) => message.to_string(),
                    // A question has its short name there; other fields
                    // have their name, and a description for whoever fills
                    // them in.
                    (_, Some(description)) if name.starts_with("question_") => {
                        description.to_string()
                    }
                    (Some(title), _) => title.to_string(),
                    (None, Some(description)) => description.to_string(),
                    (None, None) => name.clone(),
                },
                answer: content.and_then(|content| {
                    let own = own_words(name, properties);
                    answer(name, own.as_deref(), property, content)
                }),
            })
            .collect();
        Self { outcome, answers }
    }
}

/// `question_10` comes after `question_2` and `q10` after `q2`; other names
/// keep their order.
pub fn place(name: &str) -> (u64, String) {
    let words = name.trim_end_matches(|c: char| c.is_ascii_digit());
    let number = name[words.len()..].parse().ok();
    let number = number.filter(|_| words.ends_with('_') || words == "q" || words.is_empty());
    (number.unwrap_or(u64::MAX), name.to_string())
}

fn describe(property: &acp::ElicitationPropertySchema) -> (Option<&str>, Option<&str>) {
    use acp::ElicitationPropertySchema as Schema;
    let (title, description) = match property {
        Schema::String(s) => (&s.title, &s.description),
        Schema::Integer(s) => (&s.title, &s.description),
        Schema::Number(s) => (&s.title, &s.description),
        Schema::Boolean(s) => (&s.title, &s.description),
        Schema::Array(s) => (&s.title, &s.description),
        _ => return (None, None),
    };
    (title.as_deref(), description.as_deref())
}

fn answer(
    name: &str,
    own: Option<&str>,
    property: &acp::ElicitationPropertySchema,
    content: &BTreeMap<String, acp::ElicitationContentValue>,
) -> Option<String> {
    use acp::ElicitationContentValue as Value;
    let label = |value: &str| {
        options(property)
            .iter()
            .find(|option| option.value == value)
            .map_or(value, |option| &option.title)
            .to_string()
    };
    let mut parts = match content.get(name) {
        // What was typed into any other form may be private.
        Some(Value::String(_)) if !has_choices(property) => vec!["(filled in)".to_string()],
        Some(Value::String(value)) => vec![label(value)],
        Some(Value::StringArray(values)) => values.iter().map(|value| label(value)).collect(),
        Some(Value::Boolean(yes)) => vec![if *yes { "Yes" } else { "No" }.to_string()],
        Some(Value::Integer(number)) => vec![number.to_string()],
        Some(Value::Number(number)) => vec![number.to_string()],
        _ => Vec::new(),
    };
    if let Some(Value::String(own)) = own.and_then(|own| content.get(own)) {
        parts.push(own.clone());
    }
    (!parts.is_empty()).then(|| parts.join(", "))
}

fn has_choices(property: &acp::ElicitationPropertySchema) -> bool {
    matches!(property, acp::ElicitationPropertySchema::String(s)
        if s.one_of.is_some() || s.enum_values.is_some())
}

fn options(property: &acp::ElicitationPropertySchema) -> &[acp::EnumOption] {
    match property {
        acp::ElicitationPropertySchema::String(s) => s.one_of.as_deref().unwrap_or_default(),
        acp::ElicitationPropertySchema::Array(s) => match &s.items {
            acp::MultiSelectItems::Titled(items) => &items.options,
            _ => &[],
        },
        _ => &[],
    }
}
