// Holdfast: durable memory and state for AI agents. A typed client.
//
//   import { Holdfast, HoldfastError } from "holdfast-sdk";
//
//   const hf = new Holdfast({ namespace: "my-agent" });   // HOLDFAST_URL, HOLDFAST_API_KEY
//   await hf.memoryAdd({ content: "Ada prefers TypeScript for new services." });
//   const { memories } = await hf.memorySearch({ query: "what does Ada like?" });
//
// Every operation of the server is a method (memory_add is memoryAdd). Results are the JSON the
// server answers with, typed: a single record sits under a field named for what it is (memory,
// document, event, entity), a list under the plural.

export * from "./generated.ts";
export { DEFAULT_URL, Holdfast, HoldfastError, type HoldfastOptions, type UpdateStateOptions } from "./client.ts";
