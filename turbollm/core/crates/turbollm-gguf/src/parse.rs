//! `parseHeader` (`gguf.ts:402-509`): the magic, the version, the KV pairs dispatched in the TypeScript order,
//! then the tensor infos.

use crate::error::GgufError;
use crate::meta::GgufMeta;
use crate::quant::{ftype_quant_label, is_bogus_general_name};
use crate::reader::Reader;
use crate::source::ReadAt;
use crate::tensors::{DEFAULT_ALIGNMENT, TensorLayout, read_tensor_layout};
use crate::value::{
    T_STRING, for_each_number, js_max, read_bool_array, read_number_or_max, read_scalar,
    read_string, read_string_array, skip_value,
};

const MAGIC: u32 = 0x4655_4747;
/// `general.tags` entries kept: a real file lists a handful.
const MAX_TAGS: usize = 64;

pub(crate) fn parse_header<R: ReadAt>(reader: &mut Reader<R>) -> Result<GgufMeta, GgufError> {
    if reader.u32()? != MAGIC {
        return Err(GgufError::NotGguf);
    }
    let version = reader.u32()?;
    if version != 2 && version != 3 {
        return Err(GgufError::BadVersion(version));
    }
    let tensor_count = reader.u64()?;
    let kv_count = reader.u64()?;
    let mut fields = HeaderFields::default();
    for _ in 0..kv_count {
        let key = read_string(reader)?;
        let value_type = reader.u32()?;
        fields.read_value(reader, &key, value_type)?;
    }
    let layout = read_tensor_layout(reader, tensor_count, fields.alignment)?;
    Ok(fields.into_meta(layout))
}

/// What the KV pairs said so far: the TypeScript `m` object and the locals beside it, as JavaScript numbers
/// until the end.
struct HeaderFields {
    arch: Option<String>,
    name: Option<String>,
    quant: Option<String>,
    size_label: Option<String>,
    alignment: f64,
    native_ctx: f64,
    block_count: f64,
    embed_len: f64,
    head_count_kv: f64,
    head_count_kv_per_layer: Vec<u32>,
    key_length: Option<f64>,
    value_length: Option<f64>,
    key_length_swa: Option<f64>,
    value_length_swa: Option<f64>,
    sliding_window: f64,
    sliding_window_pattern: Vec<bool>,
    full_attention_interval: f64,
    ssm_inner_size: f64,
    ssm_state_size: f64,
    ssm_conv_kernel: f64,
    expert_count: f64,
    nextn_layers: f64,
    has_chat_template: bool,
    reasoning_effort: bool,
    chat_template: String,
    tags: Vec<String>,
    base_model_name: String,
    base_model_repo: String,
}

impl Default for HeaderFields {
    fn default() -> Self {
        HeaderFields {
            arch: None,
            name: None,
            quant: None,
            size_label: None,
            alignment: DEFAULT_ALIGNMENT,
            native_ctx: 0.0,
            block_count: 0.0,
            embed_len: 0.0,
            head_count_kv: 0.0,
            head_count_kv_per_layer: Vec::new(),
            key_length: None,
            value_length: None,
            key_length_swa: None,
            value_length_swa: None,
            sliding_window: 0.0,
            sliding_window_pattern: Vec::new(),
            full_attention_interval: 0.0,
            ssm_inner_size: 0.0,
            ssm_state_size: 0.0,
            ssm_conv_kernel: 0.0,
            expert_count: 0.0,
            nextn_layers: 0.0,
            has_chat_template: false,
            reasoning_effort: false,
            chat_template: String::new(),
            tags: Vec::new(),
            base_model_name: String::new(),
            base_model_repo: String::new(),
        }
    }
}

impl HeaderFields {
    /// The key dispatch of `gguf.ts:418-463`, branch by branch in the same order: the first match wins.
    fn read_value<R: ReadAt>(
        &mut self,
        reader: &mut Reader<R>,
        key: &str,
        value_type: u32,
    ) -> Result<(), GgufError> {
        let r = reader;
        let t = value_type;
        if key == "general.architecture" {
            self.arch = Some(read_scalar(r, t)?.into_js_string());
        } else if key == "general.name" {
            self.read_general_name(r, t)?;
        } else if key == "general.file_type" {
            let file_type = read_scalar(r, t)?.to_number();
            self.quant = Some(ftype_quant_label(file_type).unwrap_or_default().to_string());
        } else if key == "general.size_label" {
            self.size_label = Some(read_scalar(r, t)?.into_js_string());
        } else if key == "general.alignment" {
            self.alignment = read_scalar(r, t)?.to_number();
        } else if key == "general.tags" {
            self.tags = read_string_array(r, t, MAX_TAGS)?;
        } else if key == "general.base_model.0.name" {
            self.base_model_name = read_text(r, t)?;
        } else if key == "general.base_model.0.repo_url" {
            self.base_model_repo = hugging_face_repo(&read_text(r, t)?);
        } else if key.ends_with(".context_length") {
            self.native_ctx = read_number_or_max(r, t)?;
        } else if key.ends_with(".block_count") {
            self.block_count = read_number_or_max(r, t)?;
        } else if key.ends_with(".embedding_length") {
            self.embed_len = read_number_or_max(r, t)?;
        } else if key.ends_with(".attention.head_count_kv") {
            self.read_head_count_kv(r, t)?;
        } else if key.ends_with(".attention.key_length") {
            self.key_length = Some(read_number_or_max(r, t)?);
        } else if key.ends_with(".attention.value_length") {
            self.value_length = Some(read_number_or_max(r, t)?);
        } else if key.ends_with(".attention.key_length_swa") {
            self.key_length_swa = Some(read_number_or_max(r, t)?);
        } else if key.ends_with(".attention.value_length_swa") {
            self.value_length_swa = Some(read_number_or_max(r, t)?);
        } else if key.ends_with(".attention.sliding_window") {
            self.sliding_window = read_number_or_max(r, t)?;
        } else if key.ends_with(".attention.sliding_window_pattern") {
            self.sliding_window_pattern = read_bool_array(r, t)?;
        } else if key.ends_with(".full_attention_interval") {
            self.full_attention_interval = read_number_or_max(r, t)?;
        } else if key.ends_with(".ssm.inner_size") {
            self.ssm_inner_size = read_number_or_max(r, t)?;
        } else if key.ends_with(".ssm.state_size") {
            self.ssm_state_size = read_number_or_max(r, t)?;
        } else if key.ends_with(".ssm.conv_kernel") {
            self.ssm_conv_kernel = read_number_or_max(r, t)?;
        } else if key.ends_with(".expert_count") {
            self.expert_count = read_number_or_max(r, t)?;
        } else if key.ends_with(".nextn_predict_layers") {
            self.nextn_layers = read_number_or_max(r, t)?;
        } else if key == "tokenizer.chat_template" {
            self.read_chat_template(r, t)?;
        } else {
            skip_value(r, t)?;
        }
        Ok(())
    }

    /// A storage-format word is not a model name: it leaves the name as it was (`gguf.ts:422-425`).
    fn read_general_name<R: ReadAt>(
        &mut self,
        reader: &mut Reader<R>,
        value_type: u32,
    ) -> Result<(), GgufError> {
        let name = read_scalar(reader, value_type)?.into_js_string();
        if !is_bogus_general_name(&name) {
            self.name = Some(name);
        }
        Ok(())
    }

    /// The largest count always; the per-layer counts only when the file declares an array (`gguf.ts:432-440`).
    fn read_head_count_kv<R: ReadAt>(
        &mut self,
        reader: &mut Reader<R>,
        value_type: u32,
    ) -> Result<(), GgufError> {
        let mut max = 0.0;
        let mut per_layer = Vec::new();
        let is_array = for_each_number(reader, value_type, |count| {
            max = js_max(max, count);
            per_layer.push(field_u32(count));
        })?;
        self.head_count_kv = max;
        if is_array {
            self.head_count_kv_per_layer = per_layer;
        }
        Ok(())
    }

    /// Any `tokenizer.chat_template` sets the flag; only a string one is searched (`gguf.ts:453-459`).
    fn read_chat_template<R: ReadAt>(
        &mut self,
        reader: &mut Reader<R>,
        value_type: u32,
    ) -> Result<(), GgufError> {
        self.has_chat_template = true;
        if value_type != T_STRING {
            return skip_value(reader, value_type);
        }
        let template = read_scalar(reader, value_type)?.into_js_string();
        if template.contains("reasoning_effort") {
            self.reasoning_effort = true;
        }
        self.chat_template = template;
        Ok(())
    }

    /// The return literal of `gguf.ts:485-508`.
    fn into_meta(self, layout: TensorLayout) -> GgufMeta {
        GgufMeta {
            arch: self.arch.unwrap_or_else(|| "unknown".to_string()),
            name: self.name.unwrap_or_default(),
            quant: self.quant.unwrap_or_default(),
            size_label: self.size_label.unwrap_or_default(),
            native_ctx: field_u32(self.native_ctx),
            block_count: field_u32(self.block_count),
            embed_len: field_u32(self.embed_len),
            head_count_kv: field_u32(self.head_count_kv),
            head_dim: field_u32(self.key_length.or(self.value_length).unwrap_or(0.0)),
            expert_count: field_u32(self.expert_count),
            nextn_layers: field_u32(self.nextn_layers),
            has_chat_template: self.has_chat_template,
            reasoning_effort: self.reasoning_effort,
            sliding_window: field_u32(self.sliding_window),
            sliding_window_pattern: self.sliding_window_pattern,
            head_dim_swa: field_u32(self.key_length_swa.or(self.value_length_swa).unwrap_or(0.0)),
            head_count_kv_per_layer: self.head_count_kv_per_layer,
            full_attention_interval: field_u32(self.full_attention_interval),
            ssm_inner_size: field_u32(self.ssm_inner_size),
            ssm_state_size: field_u32(self.ssm_state_size),
            ssm_conv_kernel: field_u32(self.ssm_conv_kernel),
            data_end: layout.data_end,
            per_layer_embd_bytes: layout.per_layer_embd_bytes,
            chat_template: self.chat_template,
            tags: self.tags,
            base_model_name: self.base_model_name,
            base_model_repo: self.base_model_repo,
        }
    }
}

/// A string value; any other value is consumed and reads as empty.
fn read_text<R: ReadAt>(reader: &mut Reader<R>, value_type: u32) -> Result<String, GgufError> {
    if value_type != T_STRING {
        skip_value(reader, value_type)?;
        return Ok(String::new());
    }
    Ok(read_scalar(reader, value_type)?.into_js_string())
}

/// `owner/repo` of a Hugging Face model URL (`https://huggingface.co/owner/repo`, `hf.co` too, with or without a
/// trailing path); empty for anything else.
fn hugging_face_repo(url: &str) -> String {
    let rest = url
        .trim()
        .trim_start_matches("https://")
        .trim_start_matches("http://");
    let rest = rest.strip_prefix("www.").unwrap_or(rest);
    let Some(path) = rest
        .strip_prefix("huggingface.co/")
        .or_else(|| rest.strip_prefix("hf.co/"))
    else {
        return String::new();
    };
    let mut parts = path.split('/').filter(|part| !part.is_empty());
    match (parts.next(), parts.next()) {
        (Some(owner), Some(repo)) => format!("{owner}/{repo}"),
        _ => String::new(),
    }
}

/// Declared divergence D-1: the JavaScript number truncated, then saturated into `[0, u32::MAX]` (NaN is 0),
/// which is exactly Rust's float-to-integer `as` cast.
fn field_u32(number: f64) -> u32 {
    number as u32
}

#[cfg(test)]
mod tests {
    use super::*;

    const F32: u32 = 0;
    const UNKNOWN_TYPE: u32 = 9_999;
    const STRING_VALUE: u32 = 8;
    const UINT32_VALUE: u32 = 4;

    fn text(value: &str) -> Vec<u8> {
        let mut bytes = (value.len() as u64).to_le_bytes().to_vec();
        bytes.extend(value.as_bytes());
        bytes
    }

    fn string_pair(key: &str, value: &str) -> Vec<u8> {
        let mut bytes = text(key);
        bytes.extend(STRING_VALUE.to_le_bytes());
        bytes.extend(text(value));
        bytes
    }

    fn uint32_pair(key: &str, value: u32) -> Vec<u8> {
        let mut bytes = text(key);
        bytes.extend(UINT32_VALUE.to_le_bytes());
        bytes.extend(value.to_le_bytes());
        bytes
    }

    fn tensor_info(name: &str, dims: &[u64], tensor_type: u32) -> Vec<u8> {
        let mut bytes = text(name);
        bytes.extend((dims.len() as u32).to_le_bytes());
        bytes.extend(dims.iter().flat_map(|dim| dim.to_le_bytes()));
        bytes.extend(tensor_type.to_le_bytes());
        bytes.extend(0u64.to_le_bytes());
        bytes
    }

    fn header(pairs: &[Vec<u8>], tensors: &[Vec<u8>]) -> GgufMeta {
        let mut bytes = MAGIC.to_le_bytes().to_vec();
        bytes.extend(3u32.to_le_bytes());
        bytes.extend((tensors.len() as u64).to_le_bytes());
        bytes.extend((pairs.len() as u64).to_le_bytes());
        bytes.extend(pairs.concat());
        bytes.extend(tensors.concat());
        parse_header(&mut Reader::new(bytes.as_slice(), u64::MAX)).unwrap()
    }

    #[test]
    fn per_layer_embd_bytes_sums_matching_tensors() {
        let meta = header(
            &[],
            &[
                tensor_info("per_layer_token_embd.weight", &[4, 8], F32),
                tensor_info("token_embd.weight", &[4, 8], F32),
            ],
        );
        assert_eq!(meta.per_layer_embd_bytes, 128);
    }

    #[test]
    fn per_layer_embd_bytes_zero_without_table() {
        let meta = header(&[], &[tensor_info("token_embd.weight", &[4, 8], F32)]);
        assert_eq!(meta.per_layer_embd_bytes, 0);
    }

    #[test]
    fn per_layer_embd_bytes_ignores_a_table_of_unknown_type() {
        let meta = header(
            &[],
            &[
                tensor_info("per_layer_token_embd.weight", &[4, 8], UNKNOWN_TYPE),
                tensor_info("token_embd.weight", &[4, 8], F32),
            ],
        );
        assert_eq!(meta.per_layer_embd_bytes, 0);
        assert_eq!(meta.data_end, 0);
    }

    #[test]
    fn chat_template_is_returned() {
        let template = "{{ messages }} reasoning_effort";
        let meta = header(&[string_pair("tokenizer.chat_template", template)], &[]);
        assert_eq!(meta.chat_template, template);
        assert!(meta.has_chat_template && meta.reasoning_effort);
    }

    fn string_array_pair(key: &str, values: &[&str]) -> Vec<u8> {
        let mut bytes = text(key);
        bytes.extend(9u32.to_le_bytes());
        bytes.extend(STRING_VALUE.to_le_bytes());
        bytes.extend((values.len() as u64).to_le_bytes());
        for value in values {
            bytes.extend(text(value));
        }
        bytes
    }

    #[test]
    fn a_draft_models_tags_and_base_model_are_read() {
        let meta = header(
            &[
                string_pair("general.architecture", "dflash"),
                string_array_pair(
                    "general.tags",
                    &["speculative-decoding", "dspark", "draft-model"],
                ),
                string_pair("general.base_model.0.name", "LFM3 1.7B"),
                string_pair(
                    "general.base_model.0.repo_url",
                    "https://huggingface.co/LiquidAI/LFM3-1.7B",
                ),
                uint32_pair("dflash.block_size", 8),
            ],
            &[],
        );
        assert_eq!(meta.arch, "dflash");
        assert_eq!(meta.tags, ["speculative-decoding", "dspark", "draft-model"]);
        assert_eq!(meta.base_model_name, "LFM3 1.7B");
        assert_eq!(meta.base_model_repo, "LiquidAI/LFM3-1.7B");
    }

    #[test]
    fn tags_and_base_model_are_empty_when_absent_or_of_another_type() {
        let absent = header(&[], &[]);
        assert!(
            absent.tags.is_empty()
                && absent.base_model_name.is_empty()
                && absent.base_model_repo.is_empty()
        );
        let other = header(
            &[
                uint32_pair("general.tags", 3),
                uint32_pair("general.base_model.0.name", 4),
            ],
            &[],
        );
        assert!(other.tags.is_empty() && other.base_model_name.is_empty());
    }

    #[test]
    fn only_a_hugging_face_url_names_a_repo() {
        assert_eq!(
            hugging_face_repo("https://huggingface.co/LiquidAI/LFM3-1.7B"),
            "LiquidAI/LFM3-1.7B"
        );
        assert_eq!(
            hugging_face_repo("https://hf.co/owner/repo/tree/main"),
            "owner/repo"
        );
        assert_eq!(
            hugging_face_repo("https://www.huggingface.co/owner/repo/"),
            "owner/repo"
        );
        assert_eq!(hugging_face_repo("https://github.com/owner/repo"), "");
        assert_eq!(hugging_face_repo("https://huggingface.co/owner"), "");
        assert_eq!(hugging_face_repo(""), "");
    }

    #[test]
    fn chat_template_is_empty_when_absent_or_not_a_string() {
        assert_eq!(header(&[], &[]).chat_template, "");
        let meta = header(&[uint32_pair("tokenizer.chat_template", 7)], &[]);
        assert_eq!(meta.chat_template, "");
        assert!(meta.has_chat_template);
    }
}
