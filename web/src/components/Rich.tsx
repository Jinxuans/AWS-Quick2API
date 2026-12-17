import { Fragment, type ReactNode } from "react";

/**
 * Fills `{name}` placeholders of an already translated sentence with React
 * nodes, so markup can sit inside a whole-sentence key: the sentence keeps its
 * own word order in every language. A placeholder with no node stays as is.
 */
export function rich(text: string, nodes: Record<string, ReactNode>): ReactNode {
  return text.split(/\{(\w+)\}/).map((part, i) =>
    i % 2 === 0 ? <Fragment key={i}>{part}</Fragment> : <Fragment key={i}>{part in nodes ? nodes[part] : `{${part}}`}</Fragment>,
  );
}
