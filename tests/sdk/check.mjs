// Drive the gateway with the official OpenAI TypeScript SDK and the fake provider.
// Usage: node tests/sdk/check.mjs [base URL]
import assert from "node:assert/strict";
import OpenAI from "openai";
import { VERSION } from "openai/version";

const url = process.argv[2] ?? "http://127.0.0.1:8080";
const client = new OpenAI({
  apiKey: "tgw_k_dev_" + "de".repeat(32), // development key, valid only for the fake provider
  baseURL: url + "/v1", organization: null, project: null, maxRetries: 0, timeout: 20_000,
});
const tools = [{ type: "function", function: { name: "get_weather", parameters: { type: "object" } } }];

const ask = (script, options = {}) =>
  client.chat.completions.create({
    model: "chat-default",
    messages: [{ role: "user", content: "fake:" + JSON.stringify(script) }],
    ...options,
  });

const checks = {
  async complete() {
    const answer = await ask({ text: "Xin chào" });
    assert.equal(answer.choices[0].message.content, "Xin chào");
    assert.equal(answer.choices[0].finish_reason, "stop");
    assert.ok(answer.usage.total_tokens > 0);
  },
  async stream() {
    let text = "", finish, usage;
    for await (const chunk of await ask({ text: "Xin chào", chunk_runes: 2 }, { stream: true, stream_options: { include_usage: true } })) {
      text += chunk.choices[0]?.delta.content ?? "";
      finish = chunk.choices[0]?.finish_reason ?? finish;
      usage = chunk.usage ?? usage;
    }
    assert.equal(text, "Xin chào");
    assert.equal(finish, "stop");
    assert.ok(usage.total_tokens > 0);
  },
  async toolLoop() {
    const call = { tool_call: { name: "get_weather", arguments: '{"city": "Hà Nội"}' } };
    const { message } = (await ask(call, { tools })).choices[0];
    assert.deepEqual(JSON.parse(message.tool_calls[0].function.arguments), { city: "Hà Nội" });
    let text = "";
    for await (const chunk of await ask(call, { tools, stream: true })) {
      for (const part of chunk.choices[0]?.delta.tool_calls ?? []) text += part.function?.arguments ?? "";
    }
    assert.deepEqual(JSON.parse(text), { city: "Hà Nội" });
    const answer = await client.chat.completions.create({
      model: "chat-default", tools,
      messages: [
        { role: "user", content: "weather?" }, message,
        { role: "tool", tool_call_id: message.tool_calls[0].id, content: "31" },
      ],
    });
    assert.equal(answer.choices[0].finish_reason, "stop");
  },
  async interruptedStream() {
    let received = "";
    await assert.rejects(async () => {
      for await (const chunk of await ask({ text: "abcdef", chunk_runes: 1, disconnect_after: 3 }, { stream: true })) {
        received += chunk.choices[0]?.delta.content ?? "";
      }
    }, (error) => error instanceof OpenAI.APIError && error.code === "stream_interrupted");
    assert.notEqual(received, "");
  },
  async refused() {
    await assert.rejects(ask({ status: 503 }), { status: 503, code: "no_healthy_deployment" });
    await assert.rejects(ask({ status: 400 }), { status: 502, code: "provider_error" });
  },
};

for (const [name, check] of Object.entries(checks)) {
  await check();
  console.log("ok", name);
}
console.log("OpenAI TypeScript SDK", VERSION, "passed");
