// The gateway selects a channel before every attempt. The client selects
// only dc-jev. Do not fall through on a valid negative or low-confidence answer.
const MODEL = "dc-jev";
const ROUTES = [
  { root: "https://api.siliconflow.cn", path: "/v1/systemone", model: "Kev-4b", field: "free_input", reserve: 0 },
  { root: "https://ark.cn-beijing.volces.com", path: "/api/v1/systemone", model: "doubao-seed-2-1-lite-260915", field: "ark_input", reserve: 131072 },
  { root: "https://maas-api.antdigital.com", path: "/v1/systemone", model: "lingdt-decision-1.1-27b", field: "ant_input", reserve: 65536 },
  { root: "https://g.desirecore.cc", path: "/typesafe/v1/systemone", model: "jev-preview", field: "jev_input", reserve: 65536 },
];

function inputPrice(en, zh) {
  return { type: "number", unit: "token", description: { en: en + " input token unit price", zh: zh + "输入 Token 单价" } };
}

function facts(route, input) {
  const values = { free_input: 0, ark_input: 0, ant_input: 0, jev_input: 0 };
  values[route.field] = input;
  return values;
}

export const meta = {
  apiVersion: 1, key: "dcjev", name: "DC Jev", version: "1.0.0",
  author: { name: "DesireCore" },
  description: {
    en: "Text decisions with channel failover and per-provider input billing",
    zh: "按渠道优先级切换的文本决策服务，按实际供方输入量结算",
  },
  models: [MODEL], fetchMode: "per_task", upstreams: ["vendor", "new_api"],
  requiredCapabilities: ["json-order@1"],
  routes: [{
    method: "POST", path: "/v1/systemone", type: "submit", models: [MODEL],
    decode: "decide", render: "decision", retainResult: false,
  }],
  usageSchema: {
    free_input: inputPrice("Kev-4b", "Kev-4b "),
    ark_input: inputPrice("Doubao Seed Lite", "豆包 Seed Lite "),
    ant_input: inputPrice("LingDT 27B", "LingDT 27B "),
    jev_input: inputPrice("TypeSafe Jev", "TypeSafe Jev "),
  },
  usageExamples: ROUTES.map(route => ({ label: route.model + " · 1000 tokens", facts: facts(route, 1000) })),
};

function routeOf(ctx) {
  // Both the host and credential kind are pinned to the selected channel,
  // never taken from request metadata, options, response or client headers.
  const base = ctx.baseUrl.replace(/\/+$/, "");
  for (const route of ROUTES) {
    const kind = route.field === "jev_input" ? "new_api" : "vendor";
    if (ctx.upstream.kind !== kind) continue;
    if (base === route.root || base === route.root + "/v1") return route;
    if (route.field === "ark_input" && (base === route.root + "/api" || base === route.root + "/api/v3")) return route;
  }
  throw new Error("DC Jev channel and upstream do not match");
}

function object(x) {
  return x !== null && typeof x === "object" && !Array.isArray(x);
}

function validate(body) {
  if (!object(body) || typeof body.model !== "string" || body.model.toLowerCase() !== MODEL ||
      Object.keys(body).some(k => !["model", "state", "questions"].includes(k))) throw new Error("Expected a DC Jev text request");
  if (typeof body.state !== "string" && !object(body.state) && !Array.isArray(body.state)) throw new Error("Missing decision state");
  if (!object(body.questions) || !Object.keys(body.questions).length) throw new Error("Missing decision questions");
  for (const key of Object.keys(body.questions)) {
    const q = body.questions[key];
    if (!object(q) || !["choice", "score", "noul"].includes(q.type)) throw new Error("Expected choice, score or noul");
    if (q.type === "choice" && (!object(q.criteria) || !Object.keys(q.criteria).length || Object.keys(q.criteria).length > 255)) throw new Error("Invalid options");
    if (q.type === "score" && (!Array.isArray(q.criteria) || !q.criteria.length || q.criteria.length > 10)) throw new Error("Invalid rubric");
    if (q.type === "noul" && q.criteria != null && !object(q.criteria)) throw new Error("Invalid judgment criteria");
  }
}

export const native = {
  decide(ctx) {
    if (!ctx.body || ctx.body.kind !== "json") throw new Error("Expected a JSON request");
    validate(ctx.body.value);
    return { kind: "submit", model: MODEL, action: "decision", requestBody: ctx.body.value };
  },
  decision(ctx, task) {
    if (!task.data || !task.data.answers) throw new Error("No decision result");
    return task.data;
  },
};

export function buildSubmitRequest(ctx) {
  const route = routeOf(ctx);
  const body = ctx.requestBody;
  validate(body);
  if (!ctx.apiKey) throw new Error("Missing channel credential");
  const headers = { "Content-Type": "application/json", Accept: "application/json", Authorization: "Bearer " + ctx.apiKey };
  if (route.field === "ark_input") headers["ark-beta-systemone-api"] = "true";
  return {
    method: "POST", url: route.root + route.path, headers, rewriteModel: route.model,
    body: { model: route.model, state: body.state, questions: body.questions },
  };
}

function probability(p) { return Number.isFinite(p) && p >= 0 && p <= 1; }

function checkAnswer(a, q) {
  if (!object(a) || a.type !== q.type) throw new Error("Mismatched decision answer");
  if (q.type === "noul") {
    if (!probability(a.noul)) throw new Error("Invalid judgment");
    return;
  }
  const keys = Object.keys(q.criteria);
  if (!probability(a.confidence) || !object(a.probabilities) || Object.keys(a.probabilities).length !== keys.length ||
      keys.some(k => !probability(a.probabilities[k]))) throw new Error("Incomplete probabilities");
  const mass = keys.reduce((sum, k) => sum + a.probabilities[k], 0);
  if (Math.abs(mass - 1) > 0.05 + keys.length * Number.EPSILON) throw new Error("Invalid distribution");
  if (q.type === "choice" && (!keys.includes(a.choice) ||
      keys.some(k => a.probabilities[k] > a.probabilities[a.choice]))) throw new Error("Invalid choice");
  if (q.type === "score" && (!Number.isFinite(a.score) || !object(a.legend) ||
      Object.keys(a.legend).some(k => typeof a.legend[k] !== "string" && !object(a.legend[k]) && !Array.isArray(a.legend[k])))) throw new Error("Invalid score");
}

function tokens(n) {
  if (!Number.isSafeInteger(n) || n < 0) throw new Error("Invalid token usage");
  return n;
}

export function parseSubmitResponse(ctx, resp) {
  const route = routeOf(ctx);
  const data = resp.body;
  if (resp.statusCode < 200 || resp.statusCode >= 300 || !object(data) || data.error ||
      (route.field === "ant_input" && data.errorCode !== 0)) throw new Error("Decision upstream failed");
  const questions = ctx.requestBody.questions;
  if (!object(data.usage) || !object(data.answers) || Object.keys(data.answers).length !== Object.keys(questions).length) throw new Error("Incomplete decision");
  for (const key of Object.keys(questions)) checkAnswer(data.answers[key], questions[key]);
  const usage = { input_tokens: tokens(data.usage.input_tokens), output_tokens: tokens(data.usage.output_tokens) };
  return {
    taskId: ctx.publicTaskId, taskData: { model: MODEL, answers: data.answers, usage },
    immediate: { status: "SUCCESS", progress: "100%" },
  };
}

// Reserve the selected paid upstream's maximum input on that attempt only.
// Recalculate the complete vector from host-owned routing and actual usage.
export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") return null;
  const route = routeOf(ctx);
  return facts(route, route.reserve);
}

export function extractUsageOnComplete(ctx, result, data) {
  return facts(routeOf(ctx), tokens(data.usage.input_tokens));
}

export function buildQueryRequest() { throw new Error("Synchronous decisions cannot be polled"); }
export function parseTaskResult() { throw new Error("Synchronous decisions cannot be polled"); }
