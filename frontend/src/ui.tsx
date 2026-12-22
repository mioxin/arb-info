import { type ButtonHTMLAttributes, type ReactNode, useEffect, useState } from "react";
import { ApiError, explain, noAnswer } from "./api";
import type { Preset } from "./types";

// useCooldown counts down the seconds until error's Retry-After allows the
// next attempt.
function useCooldown(error: unknown): number {
  const until = error instanceof ApiError ? error.retryAt ?? 0 : 0;
  const [, tick] = useState(0);
  useEffect(() => {
    const timer = window.setInterval(() => {
      tick((count) => count + 1);
      if (Date.now() >= until) window.clearInterval(timer);
    }, 500);
    return () => window.clearInterval(timer);
  }, [until]);
  return Math.max(0, Math.ceil((until - Date.now()) / 1000));
}

// ErrorNote explains a failure. Without an answer nobody knows whether a
// change was made: creates, which are not safe to repeat, name what may
// exist now in mayExist.
export function ErrorNote({ error, onRetry, mayExist }:
  { error: unknown; onRetry?: () => void; mayExist?: string }) {
  const wait = useCooldown(error);
  if (!error) return null;
  const unconfirmed = mayExist && noAnswer(error);
  return (
    <p className="note error" role="alert" data-testid="error">
      {unconfirmed
        ? `The server did not confirm the change. ${mayExist} may have been created: check the list before you try again.`
        : explain(error)}
      {!unconfirmed && wait > 0 && ` Try again in ${wait} s.`}
      {onRetry && <> <button type="button" disabled={wait > 0} onClick={onRetry}>Try again</button></>}
    </p>
  );
}

type Action = { isPending: boolean; error: unknown };

// ActionButton is disabled while its action runs and until a Retry-After
// has passed.
export function ActionButton({ action, disabled, ...rest }:
  ButtonHTMLAttributes<HTMLButtonElement> & { action: Action }) {
  const wait = useCooldown(action.error);
  return <button type="button" {...rest} disabled={disabled || action.isPending || wait > 0} />;
}

// ConfirmButton asks once more before a change that cannot be undone.
export function ConfirmButton({ action, onConfirm, children, testid }:
  { action: Action; onConfirm: () => void; children: ReactNode; testid?: string }) {
  const [asking, setAsking] = useState(false);
  if (!asking) {
    return <ActionButton action={action} data-testid={testid} onClick={() => setAsking(true)}>{children}</ActionButton>;
  }
  return (
    <Confirm action={action} testid={testid} onCancel={() => setAsking(false)}
      onConfirm={() => { setAsking(false); onConfirm(); }}>{children}</Confirm>
  );
}

// Confirm is the second step of a change that cannot be undone.
export function Confirm({ action, onConfirm, onCancel, children, testid }:
  { action: Action; onConfirm: () => void; onCancel: () => void; children: ReactNode; testid?: string }) {
  return (
    <span className="confirm">
      <ActionButton action={action} className="danger" data-testid={testid && `${testid}-confirm`}
        onClick={onConfirm}>Confirm: {children}</ActionButton>
      <button type="button" onClick={onCancel}>Cancel</button>
    </span>
  );
}

// OneTimeSecret shows a secret that the server returns only once. It lives
// in the page's memory until dismissed.
export function OneTimeSecret({ value, testid, onDismiss, children }:
  { value: string; testid: string; onDismiss: () => void; children: ReactNode }) {
  const [copied, setCopied] = useState(false);
  const copy = () => navigator.clipboard.writeText(value).then(() => setCopied(true), () => setCopied(false));
  return (
    <div className="note secret">
      <p>{children}</p>
      <code data-testid={testid}>{value}</code>
      <p>
        <button type="button" onClick={() => void copy()}>{copied ? "Copied" : "Copy"}</button>{" "}
        <button type="button" data-testid={`${testid}-dismiss`} onClick={onDismiss}>Done, hide it</button>
      </p>
    </div>
  );
}

export function Time({ value }: { value: string | number | null | undefined }) {
  if (value === null || value === undefined) return <>—</>;
  const date = new Date(value);
  return <time dateTime={date.toISOString()} title={date.toISOString()}>{date.toLocaleString()}</time>;
}

type Pages = { hasNextPage: boolean; isFetchingNextPage: boolean; fetchNextPage: () => unknown };

export function LoadMore({ list }: { list: Pages }) {
  if (!list.hasNextPage) return null;
  return (
    <button type="button" data-testid="load-more" disabled={list.isFetchingNextPage}
      onClick={() => void list.fetchNextPage()}>Load more</button>
  );
}

export function toggle<T>(list: T[], value: T): T[] {
  return list.includes(value) ? list.filter((item) => item !== value) : [...list, value];
}

export function Checkboxes<T extends string>({ legend, options, value, onChange }:
  { legend: string; options: readonly T[]; value: T[]; onChange: (value: T[]) => void }) {
  return (
    <fieldset>
      <legend>{legend}</legend>
      {options.map((option) => (
        <label key={option} className="check">
          <input type="checkbox" checked={value.includes(option)} onChange={() => onChange(toggle(value, option))} />
          {option}
        </label>
      ))}
    </fieldset>
  );
}

// PresetSize selects a preset and one of its sizes. A value the deployment
// no longer offers stays visible until another is chosen.
export function PresetSize({ presets, preset, size, disabled, any, onChange }: {
  presets: Preset[]; preset: string; size: string; disabled?: boolean;
  any?: boolean; // offer an empty "any" choice
  onChange: (preset: string, size: string) => void;
}) {
  const versions = presets.map((item) => item.preset_version);
  const sizes = presets.find((item) => item.preset_version === preset)?.quote_budgets ?? [];
  const choose = (next: string) => {
    const offered = presets.find((item) => item.preset_version === next)?.quote_budgets ?? [];
    onChange(next, offered.includes(size) ? size : any ? "" : offered[0] ?? "");
  };
  return (
    <>
      <label>Preset
        <select value={preset} disabled={disabled} required={!any} data-testid="preset"
          onChange={(event) => choose(event.target.value)}>
          {any && <option value="">Any</option>}
          {preset && !versions.includes(preset) && <option value={preset}>{preset} (retired)</option>}
          {versions.map((version) => <option key={version}>{version}</option>)}
        </select>
      </label>
      <label>Size
        <select value={size} disabled={disabled} required={!any} data-testid="size"
          onChange={(event) => onChange(preset, event.target.value)}>
          {any && <option value="">Any</option>}
          {size && !sizes.includes(size) && <option value={size}>{size}</option>}
          {sizes.map((item) => <option key={item}>{item}</option>)}
        </select>
      </label>
    </>
  );
}

// unit is the short name of a canonical asset ID ("synthetic:USDT").
export const unit = (asset: string) => asset.slice(asset.lastIndexOf(":") + 1);
