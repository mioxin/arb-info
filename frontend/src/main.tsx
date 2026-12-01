import { createRoot } from "react-dom/client";
import "./style.css";

function Workspace() {
  return (
    <main>
      <header>ArbAnalytics</header>
      <section aria-labelledby="market-heading">
        <p className="context">Synthetic workspace</p>
        <h1 id="market-heading">Spot markets</h1>
        <p className="description">Signal delivery is awaiting the first synthetic feed.</p>
        <dl>
          <div><dt>Instrument</dt><dd>BTC / USDT</dd></div>
          <div><dt>Simulated venues</dt><dd>sim-a · sim-b</dd></div>
        </dl>
      </section>
    </main>
  );
}

const root = document.getElementById("root");
if (!root) throw new Error("Missing application root");
createRoot(root).render(<Workspace />);
