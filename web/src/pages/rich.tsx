import { Fragment, type ReactNode } from "react";

/**
 * Puts elements into a translated sentence at its `{name}` slots, so a whole
 * sentence stays one translation key even when part of it is bold or a link:
 * pass the translated sentence and an element for each slot, e.g. a bold name
 * for `{b}`. `t()` leaves a slot it was given no value for, and this fills it.
 */
export function rich(text: string, slots: Record<string, ReactNode>): ReactNode {
  const parts = text.split(/\{(\w+)\}/);
  return (
    <>
      {parts.map((part, i) => {
        if (i % 2 === 0) return part;
        return part in slots ? <Fragment key={i}>{slots[part]}</Fragment> : `{${part}}`;
      })}
    </>
  );
}
