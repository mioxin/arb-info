import { RuleEditor } from "../rules";
import type { Me } from "../types";

export function Rules({ me }: { me: Me }) {
  const allowed = me.grants.includes("bot");
  return (
    <section>
      <h1>Alert rules</h1>
      <p className="description">
        The bot writes to you when a signal of the chosen view reaches the threshold. At most 20 rules.
      </p>
      {!allowed && (
        <p className="note">Your account has no bot access. Ask an admin for the bot grant to create or edit rules.</p>
      )}
      <RuleEditor path="/v1/rules" canWrite={allowed} />
    </section>
  );
}
