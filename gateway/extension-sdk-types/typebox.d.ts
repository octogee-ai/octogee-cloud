export type TSchema = Record<string, unknown>;
export type TProperties = Record<string, TSchema>;

export type SchemaOptions = {
  description?: string;
  title?: string;
  default?: unknown;
  examples?: unknown[];
  additionalProperties?: boolean | TSchema;
  minLength?: number;
  maxLength?: number;
  pattern?: string;
  format?: string;
  minimum?: number;
  maximum?: number;
  minItems?: number;
  maxItems?: number;
  uniqueItems?: boolean;
  [key: string]: unknown;
};

export declare const Type: {
  String(options?: SchemaOptions): TSchema;
  Number(options?: SchemaOptions): TSchema;
  Integer(options?: SchemaOptions): TSchema;
  Boolean(options?: SchemaOptions): TSchema;
  Null(options?: SchemaOptions): TSchema;
  Literal(value: string | number | boolean, options?: SchemaOptions): TSchema;
  Array(items: TSchema, options?: SchemaOptions): TSchema;
  Object(properties: Record<string, TSchema>, options?: SchemaOptions): TSchema;
  Union(anyOf: readonly TSchema[], options?: SchemaOptions): TSchema;
  Optional<T extends TSchema>(schema: T): T;
};
