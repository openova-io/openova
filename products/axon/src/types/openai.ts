// ── Tool calling ─────────────────────────────────────────────────────

export interface FunctionDefinition {
  name: string;
  description?: string;
  parameters?: Record<string, unknown>;
  strict?: boolean;
}

export interface Tool {
  type: "function";
  function: FunctionDefinition;
}

export interface FunctionCall {
  name: string;
  arguments: string;
}

export interface ToolCall {
  id: string;
  type: "function";
  function: FunctionCall;
}

// ── Messages ────────────────────────────────────────────────────────

export type ContentPart =
  | { type: "text"; text: string }
  | { type: "image_url"; image_url: { url: string; detail?: string } }
  /** file_data is a data: URL; file_url (https) is Axon's, for the input_file items of the Responses API. */
  | { type: "file"; file: { file_data?: string; file_url?: string; file_id?: string; filename?: string } }
  | { type: "refusal"; refusal: string };

export interface ChatMessage {
  role: "system" | "developer" | "user" | "assistant" | "tool";
  content?: string | ContentPart[] | null;
  name?: string;
  tool_calls?: ToolCall[];
  tool_call_id?: string;
  /** Of an assistant message sent back; not passed on. */
  refusal?: string | null;
  reasoning_content?: string | null;
  reasoning?: string | null;
}

// ── Request ─────────────────────────────────────────────────────────

export interface ResponseFormat {
  type: "text" | "json_object" | "json_schema";
  json_schema?: { name?: string; description?: string; schema?: Record<string, unknown>; strict?: boolean | null };
}

export type ToolChoice =
  | "none"
  | "auto"
  | "required"
  | { type: "function"; function: { name: string } }
  | { type: "allowed_tools"; allowed_tools: { mode: "auto" | "required"; tools: { type: "function"; function: { name: string } }[] } };

export interface StreamOptions {
  include_usage?: boolean;
  /** vLLM */
  continuous_usage_stats?: boolean;
}

export interface ChatCompletionRequest {
  // Core
  model?: string;
  messages: ChatMessage[];
  stream?: boolean;

  // Generation parameters
  max_tokens?: number | null;
  max_completion_tokens?: number | null;
  temperature?: number | null;
  top_p?: number | null;
  n?: number | null;
  stop?: string | string[] | null;
  frequency_penalty?: number | null;
  presence_penalty?: number | null;
  logit_bias?: Record<string, number> | null;
  logprobs?: boolean | null;
  top_logprobs?: number | null;
  seed?: number | null;

  // Tool calling
  tools?: Tool[];
  tool_choice?: ToolChoice | null;
  parallel_tool_calls?: boolean | null;

  // Output format
  response_format?: ResponseFormat | null;
  reasoning_effort?: string | null;

  // Prompt cache
  prompt_cache_key?: string | null;
  prompt_cache_retention?: "in_memory" | "in-memory" | "24h" | null;

  // vLLM
  top_k?: number | null;
  min_p?: number | null;
  repetition_penalty?: number | null;
  include_stop_str_in_output?: boolean;
  continue_final_message?: boolean;
  chat_template_kwargs?: Record<string, unknown> | null;
  guided_json?: string | Record<string, unknown> | null;
  guided_choice?: string[] | null;
  structured_outputs?: { json?: string | Record<string, unknown>; choice?: string[]; json_object?: boolean } | null;

  // Streaming
  stream_options?: StreamOptions | null;

  // Metadata
  user?: string;
  store?: boolean;
  metadata?: Record<string, string>;
}

// ── Response ────────────────────────────────────────────────────────

export interface ChatCompletionUsage {
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  prompt_tokens_details: {
    cached_tokens: number;
    cache_write_tokens: number;
    audio_tokens?: number;
  };
  completion_tokens_details?: {
    reasoning_tokens: number;
    audio_tokens: number;
    accepted_prediction_tokens: number;
    rejected_prediction_tokens: number;
  };
}

export interface ChatCompletionChoice {
  index: number;
  message: {
    role: "assistant";
    content: string | null;
    tool_calls?: ToolCall[];
    refusal?: string | null;
    annotations?: unknown[];
    reasoning_content?: string;
    reasoning?: string;
  };
  logprobs: null;
  finish_reason: "stop" | "length" | "tool_calls" | "content_filter" | null;
  /** vLLM: the stop string that ended the answer. */
  stop_reason?: string | null;
}

export interface ChatCompletionResponse {
  id: string;
  object: "chat.completion";
  created: number;
  model: string;
  system_fingerprint: string | null;
  service_tier?: string | null;
  choices: ChatCompletionChoice[];
  usage: ChatCompletionUsage;
}

// ── Streaming ───────────────────────────────────────────────────────

export interface ToolCallDelta {
  index: number;
  id?: string;
  type?: "function";
  function?: { name?: string; arguments?: string };
}

export interface ChatCompletionChunkDelta {
  role?: "assistant";
  content?: string | null;
  refusal?: string | null;
  reasoning_content?: string;
  reasoning?: string;
  tool_calls?: ToolCallDelta[];
}

export interface ChatCompletionChunkChoice {
  index: number;
  delta: ChatCompletionChunkDelta;
  logprobs: null;
  finish_reason: "stop" | "length" | "tool_calls" | "content_filter" | null;
  stop_reason?: string | null;
}

export interface ChatCompletionChunk {
  id: string;
  object: "chat.completion.chunk";
  created: number;
  model: string;
  system_fingerprint: string | null;
  service_tier?: string | null;
  choices: ChatCompletionChunkChoice[];
  usage?: ChatCompletionUsage | null;
}

// ── Models ──────────────────────────────────────────────────────────

export interface ModelObject {
  id: string;
  object: "model";
  created: number;
  owned_by: string;
  /** vLLM */
  root?: string;
  parent?: string | null;
  max_model_len?: number;
}

export interface ModelListResponse {
  object: "list";
  data: ModelObject[];
}
