// Field builders for unit input. Every field is required unless marked
// .optional(), and each builder produces standard JSON Schema for Harnest:
//
//   input: {
//     ticket_id: s.string("Ticket to close"),
//     note: s.string("Resolution note").optional(),
//   }
//
// becomes { type: "object", properties: {...}, required: ["ticket_id"] }.

const FIELD = Symbol.for("harnest.unit.field");

class Field {
  constructor(schema, isOptional = false, shape = undefined) {
    this[FIELD] = true;
    this.schema = Object.freeze(schema);
    this.isOptional = isOptional;
    this.shape = shape;
    Object.freeze(this);
  }

  /** Let callers leave this field out. */
  optional() {
    return new Field(this.schema, true, this.shape);
  }

  /** Set the description the model reads. */
  describe(text) {
    return this.#with({ description: text });
  }

  /** Smallest value (numbers), length (strings), or item count (arrays). */
  min(limit) {
    return this.#with({ [boundKeyword(this.schema.type, "min")]: limit });
  }

  /** Largest value (numbers), length (strings), or item count (arrays). */
  max(limit) {
    return this.#with({ [boundKeyword(this.schema.type, "max")]: limit });
  }

  #with(keywords) {
    return new Field({ ...this.schema, ...keywords }, this.isOptional, this.shape);
  }
}

function boundKeyword(type, side) {
  if (type === "string") return side === "min" ? "minLength" : "maxLength";
  if (type === "array") return side === "min" ? "minItems" : "maxItems";
  return side === "min" ? "minimum" : "maximum";
}

function described(schema, description) {
  return description === undefined ? schema : { ...schema, description };
}

/** Report whether value was made by one of the s.* builders. */
export function isField(value) {
  return Boolean(value && value[FIELD]);
}

/** Build the object schema for a map of field names to fields. */
export function objectSchema(shape, description) {
  const properties = {};
  const required = [];
  for (const [name, field] of Object.entries(shape)) {
    if (!isField(field)) throw new TypeError(`input.${name} must be an s.* field`);
    properties[name] = field.schema;
    if (!field.isOptional) required.push(name);
  }
  const schema = { type: "object", properties };
  if (required.length > 0) schema.required = required;
  return described(schema, description);
}

export const s = Object.freeze({
  string: (description) => new Field(described({ type: "string" }, description)),
  number: (description) => new Field(described({ type: "number" }, description)),
  integer: (description) => new Field(described({ type: "integer" }, description)),
  boolean: (description) => new Field(described({ type: "boolean" }, description)),
  enum(values, description) {
    if (!Array.isArray(values) || values.length === 0) throw new TypeError("s.enum() needs a list of values");
    const types = new Set(values.map((value) => (Number.isInteger(value) ? "integer" : typeof value)));
    const type = types.size === 1 ? { string: "string", integer: "integer", number: "number" }[[...types][0]] : undefined;
    return new Field(described({ ...(type ? { type } : {}), enum: [...values] }, description));
  },
  array(items, description) {
    if (!isField(items)) throw new TypeError("s.array() needs an s.* field for its items");
    return new Field(described({ type: "array", items: items.schema }, description));
  },
  object(shape, description) {
    return new Field(objectSchema(shape, description), false, shape);
  },
  /** A field from raw JSON Schema; generated models use this. */
  schema(schema) {
    if (!schema || typeof schema !== "object") throw new TypeError("s.schema() needs a JSON Schema object");
    return new Field(structuredClone(schema));
  },
});

/**
 * Turn a unit's input option into JSON Schema. Accepts a map of s.* fields,
 * an s.object(...) field, or a raw JSON Schema object. Returns
 * { schema, problem } where problem is a message or undefined.
 */
export function inputSchema(input) {
  if (input === undefined) return { schema: { type: "object", properties: {} } };
  if (isField(input)) {
    if (input.schema.type !== "object") return { problem: "input must be an s.object(...) or a map of s.* fields" };
    return { schema: input.schema };
  }
  if (!input || typeof input !== "object" || Array.isArray(input)) {
    return { problem: "input must be a map of s.* fields or a JSON Schema object" };
  }
  const values = Object.values(input);
  if (values.length === 0 || values.some(isField)) {
    const raw = Object.keys(input).filter((name) => !isField(input[name]));
    if (raw.length > 0) {
      return { problem: `input.${raw[0]} must be an s.* field (do not mix s.* fields with raw JSON Schema)` };
    }
    return { schema: objectSchema(input) };
  }
  if (input.type !== "object") return { problem: 'input JSON Schema must have type "object"' };
  return { schema: input };
}
