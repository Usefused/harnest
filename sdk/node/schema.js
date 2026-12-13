// Check unit input against its JSON Schema before the handler runs, so a
// wrongly typed argument fails like it does in statically typed libraries.

/** Return a list of problems with value against schema (empty when valid). */
export function validate(schema, value, path = "input") {
  if (!schema || typeof schema !== "object") return [];
  const problems = [];
  const options = schema.anyOf ?? schema.oneOf;
  if (Array.isArray(options)) {
    // Pydantic writes Optional[X] as anyOf [X, null]; one matching branch is enough.
    if (!options.some((option) => validate(option, value, path).length === 0)) {
      problems.push(`${path} does not match any allowed type`);
    }
    return problems;
  }
  if ("const" in schema && schema.const !== value) problems.push(`${path} must be ${JSON.stringify(schema.const)}`);
  if (schema.enum && !schema.enum.some((option) => option === value)) {
    problems.push(`${path} must be one of ${JSON.stringify(schema.enum)}`);
  }
  if (schema.type && !matchesType(schema.type, value)) {
    problems.push(`${path} must be ${schema.type}`);
    return problems;
  }
  checkBounds(schema, value, path, problems);
  if (schema.type === "object") checkObject(schema, value, path, problems);
  if (schema.type === "array" && schema.items) {
    value.forEach((item, index) => problems.push(...validate(schema.items, item, `${path}[${index}]`)));
  }
  return problems;
}

function matchesType(type, value) {
  switch (type) {
    case "string":
      return typeof value === "string";
    case "integer":
      return Number.isInteger(value);
    case "number":
      return typeof value === "number" && Number.isFinite(value);
    case "boolean":
      return typeof value === "boolean";
    case "array":
      return Array.isArray(value);
    case "object":
      return value !== null && typeof value === "object" && !Array.isArray(value);
    case "null":
      return value === null;
    default:
      return true;
  }
}

function checkBounds(schema, value, path, problems) {
  checkLength(schema, value, path, problems);
  if (typeof value !== "number") return;
  if (schema.minimum !== undefined && value < schema.minimum) problems.push(`${path} must be ≥ ${schema.minimum}`);
  if (schema.maximum !== undefined && value > schema.maximum) problems.push(`${path} must be ≤ ${schema.maximum}`);
}

function checkLength(schema, value, path, problems) {
  const [low, high, unit] =
    typeof value === "string"
      ? [schema.minLength, schema.maxLength, "characters"]
      : Array.isArray(value)
        ? [schema.minItems, schema.maxItems, "items"]
        : [];
  if (!unit) return;
  if (low !== undefined && value.length < low) problems.push(`${path} must have at least ${low} ${unit}`);
  if (high !== undefined && value.length > high) problems.push(`${path} must have at most ${high} ${unit}`);
}

function checkObject(schema, value, path, problems) {
  for (const name of schema.required ?? []) {
    if (!(name in value)) problems.push(`${path}.${name} is required`);
  }
  for (const [name, property] of Object.entries(schema.properties ?? {})) {
    if (name in value) problems.push(...validate(property, value[name], `${path}.${name}`));
  }
  const extra = schema.additionalProperties;
  if (extra && typeof extra === "object" && !schema.properties) {
    for (const [name, item] of Object.entries(value)) problems.push(...validate(extra, item, `${path}.${name}`));
  }
}
