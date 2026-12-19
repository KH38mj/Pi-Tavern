// Local ESM shim for StageDog/tavern_resource mvu_zod.js.
// The host bridge already owns MVU variable state; registering a schema keeps it
// addressable for cards/tools without requiring an external CDN at runtime.
export function registerMvuSchema(schema) {
  window.__ptMvuSchema = schema;
  try {
    if (typeof window.registerVariableSchema === 'function') window.registerVariableSchema(schema);
  } catch (e) {
    console.warn('[mvu_zod] registerVariableSchema failed:', e);
  }
  return schema;
}

export default registerMvuSchema;
