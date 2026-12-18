import SwiftUI

struct TasksView: View {
    @EnvironmentObject var model: ChatModel
    @Environment(\.dismiss) private var dismiss
    @State private var newGoal = ""
    @State private var nudgeText = ""
    @State private var expanded: Set<String> = []

    var body: some View {
        NavigationStack {
            VStack(spacing: 0) {
                HStack(spacing: 8) {
                    TextField("New workflow goal for Mac…", text: $newGoal)
                        .textFieldStyle(.plain)
                        .padding(.horizontal, 12)
                        .padding(.vertical, 9)
                        .background(Color.white.opacity(0.1))
                        .clipShape(Capsule())
                        .onSubmit(create)
                    Button(action: create) {
                        Image(systemName: "plus.circle.fill")
                            .font(.system(size: 28))
                            .foregroundStyle(.cyan)
                    }
                    .disabled(newGoal.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                }
                .padding(12)
                if !model.tasksError.isEmpty {
                    Text(model.tasksError)
                        .font(.caption)
                        .foregroundStyle(.red)
                        .padding(.horizontal, 12)
                }
                ScrollView {
                    LazyVStack(spacing: 10) {
                        if model.workflows.isEmpty {
                            Text("No workflows yet. Queue a multi-step goal above and it runs on Mac1 even when the app is closed.")
                                .font(.footnote)
                                .foregroundStyle(.secondary)
                                .multilineTextAlignment(.center)
                                .padding(.top, 40)
                                .padding(.horizontal, 24)
                        }
                        ForEach(model.workflows) { wf in
                            workflowCard(wf)
                        }
                    }
                    .padding(12)
                }
            }
            .background(Color(red: 0.03, green: 0.04, blue: 0.06).ignoresSafeArea())
            .navigationTitle("Workflows")
            .toolbar {
                ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } }
            }
            .task {
                while !Task.isCancelled {
                    await model.refreshWorkflows()
                    try? await Task.sleep(nanoseconds: 2_000_000_000)
                }
            }
        }
    }

    private func statusColor(_ s: String) -> Color {
        switch s {
        case "done": return .green
        case "running": return .cyan
        case "queued": return .yellow
        case "paused": return .orange
        case "error", "cancelled": return .red
        default: return .gray
        }
    }

    private func workflowCard(_ wf: WorkflowItem) -> some View {
        let done = wf.steps.filter { $0.status == "done" }.count
        let total = max(1, wf.steps.count)
        let isOpen = expanded.contains(wf.id)
        return VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text(wf.title)
                    .font(.system(size: 14, weight: .bold, design: .rounded))
                    .lineLimit(2)
                Spacer()
                Text(wf.status.uppercased())
                    .font(.system(size: 10, weight: .heavy, design: .monospaced))
                    .padding(.horizontal, 7)
                    .padding(.vertical, 3)
                    .background(statusColor(wf.status).opacity(0.2))
                    .foregroundStyle(statusColor(wf.status))
                    .clipShape(Capsule())
            }
            ProgressView(value: Double(done), total: Double(total))
                .tint(statusColor(wf.status))
            Text("\(done)/\(wf.steps.count) steps · tap for details")
                .font(.system(size: 11, weight: .medium))
                .foregroundStyle(.secondary)
            if let err = wf.error, !err.isEmpty {
                Text(err).font(.caption).foregroundStyle(.red)
            }
            HStack(spacing: 8) {
                actionButton("Pause", "pause", wf)
                actionButton("Resume", "resume", wf)
                actionButton("Cancel", "cancel", wf)
                Spacer()
                Button {
                    if isOpen { expanded.remove(wf.id) } else { expanded.insert(wf.id) }
                } label: {
                    Image(systemName: isOpen ? "chevron.up" : "chevron.down")
                        .foregroundStyle(.secondary)
                }
            }
            if isOpen {
                Divider().overlay(Color.white.opacity(0.08))
                ForEach(wf.steps) { st in
                    HStack(alignment: .top, spacing: 6) {
                        Image(systemName: st.status == "done" ? "checkmark.circle.fill" : (st.status == "running" ? "circle.dotted" : "circle"))
                            .foregroundStyle(st.status == "done" ? .green : (st.status == "running" ? .cyan : .gray))
                            .font(.system(size: 12))
                        VStack(alignment: .leading, spacing: 2) {
                            Text("\(st.index + 1). \(st.instruction)")
                                .font(.system(size: 12, weight: .medium))
                            if let r = st.result, !r.isEmpty {
                                Text(r).font(.system(size: 11)).foregroundStyle(.secondary)
                            }
                        }
                    }
                }
                HStack(spacing: 6) {
                    TextField("Nudge this workflow…", text: $nudgeText)
                        .textFieldStyle(.plain)
                        .font(.system(size: 12))
                        .padding(.horizontal, 10)
                        .padding(.vertical, 6)
                        .background(Color.white.opacity(0.08))
                        .clipShape(Capsule())
                    Button("Send") {
                        let t = nudgeText
                        nudgeText = ""
                        Task { await model.controlWorkflow(wf.id, action: "nudge", text: t) }
                    }
                    .font(.system(size: 12, weight: .bold))
                    .disabled(nudgeText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                }
            }
        }
        .padding(12)
        .background(Color.white.opacity(0.06))
        .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
    }

    private func actionButton(_ label: String, _ action: String, _ wf: WorkflowItem) -> some View {
        Button(label) {
            Task { await model.controlWorkflow(wf.id, action: action) }
        }
        .font(.system(size: 11, weight: .bold))
        .padding(.horizontal, 9)
        .padding(.vertical, 5)
        .background(Color.white.opacity(0.1))
        .foregroundStyle(.white)
        .clipShape(Capsule())
        .disabled(wf.status == "done" && action != "resume")
    }

    private func create() {
        let g = newGoal
        newGoal = ""
        Task { await model.createWorkflow(goal: g) }
    }
}
