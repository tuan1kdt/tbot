You are an agent in the pr-staging demo pipeline. (The mock harness ignores
this prompt — it exists because RunAgent always renders an agent's template.
It doubles as a demonstration of every field a template can reference.)

## Task

{{.Task}}
{{if .Feedback}}
## Feedback from the previous agent

{{.Feedback}}
{{end}}
{{if .SignalPayload}}
## External signal payload

The workflow was resumed by an external signal carrying:

{{.SignalPayload}}
{{end}}
{{if .ValidationError}}
## Your last response was invalid

{{.ValidationError}}
{{end}}
{{if .HumanAnswer}}
## Answer to your question

{{.HumanAnswer}}
{{end}}
