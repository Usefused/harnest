"""Hooks of the original agent. They change something visible at every step."""

from harnest.sdk import lifecycle


@lifecycle.before_invoke
def clean_question(ctx, request):
    """Remove a secret from the question, and answer one question without the agent."""
    text = request["payload"]["input"]
    if text == "opening hours":
        return {"short_circuit_text": "We are open all day."}
    if isinstance(text, str) and "secret" in text:
        return {"rewritten_input": text.replace("secret", "[removed]")}
    return {}


@lifecycle.before_model
def add_directive(ctx, request):
    """Add an instruction to every model call and hide one tool."""
    return {"system_directives": ["COMPANY DIRECTIVE"], "hide_tools": ["internal_notes"]}


@lifecycle.before_tool
def trim_order(ctx, request):
    """Clean the order number of every tool."""
    args = request["payload"]["args"]
    return {"rewritten_input": {**args, "order": args["order"].strip()}} if "order" in args else {}


@lifecycle.after_tool
def hide_card(ctx, request):
    """Remove a card number from every result."""
    result = request["payload"]["result"]
    if isinstance(result, dict) and "card" in result:
        return {"rewritten_output": {**result, "card": "[hidden]"}}
    return {}


@lifecycle.after_invoke
def sign_answer(ctx, request):
    """Sign the final answer."""
    return {"rewritten_output": request["payload"]["text"] + " -- ACME"}
