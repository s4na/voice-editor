import { createRoot } from "remix/component";
import { App } from "./app";
import "./style.css";

const container = document.getElementById("app");
if (container) createRoot(container).render(<App />);
