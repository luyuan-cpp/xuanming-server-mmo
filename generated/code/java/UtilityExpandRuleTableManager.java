
package com.game.table;

import com.google.protobuf.util.JsonFormat;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ThreadLocalRandom;
import java.util.function.Predicate;

/**
 * Auto-generated config manager for UtilityExpandRule.
 * DO NOT EDIT — regenerate from Excel via Data Table Exporter.
 */
public class UtilityExpandRuleTableManager {

    private static final UtilityExpandRuleTableManager INSTANCE = new UtilityExpandRuleTableManager();

    /**
     * Internal snapshot holding all parsed data and indices.
     * load() builds a new snapshot and swaps it in, replacing the old one.
     */
    private static class Snapshot {
        final UtilityExpandRuleTableData data;
        final Map<Integer, UtilityExpandRuleTable> kvData;





        Snapshot(UtilityExpandRuleTableData data,
                 Map<Integer, UtilityExpandRuleTable> kvData) {
            this.data = data;
            this.kvData = kvData;
        }
    }

    private Snapshot snapshot = new Snapshot(
            UtilityExpandRuleTableData.getDefaultInstance(),
            Collections.emptyMap()
    );

    public static UtilityExpandRuleTableManager getInstance() {
        return INSTANCE;
    }

    public void load(String configDir, boolean useBinary) throws Exception {
        UtilityExpandRuleTableData.Builder builder = UtilityExpandRuleTableData.newBuilder();
        if (useBinary) {
            byte[] raw = Files.readAllBytes(Path.of(configDir, "utilityexpandrule.pb"));
            builder.mergeFrom(raw);
        } else {
            String json = Files.readString(Path.of(configDir, "utilityexpandrule.json"));
            JsonFormat.parser().ignoringUnknownFields().merge(json, builder);
        }
        UtilityExpandRuleTableData data = builder.build();

        Map<Integer, UtilityExpandRuleTable> kvData = new HashMap<>(data.getDataCount());

        for (UtilityExpandRuleTable row : data.getDataList()) {
            kvData.put(row.getId(), row);
        }

        this.snapshot = new Snapshot(data, kvData);
    }

    public UtilityExpandRuleTableData findAll() {
        return snapshot.data;
    }

    /** 热更契约：返回的对象属于当前快照，调用方**只存 id**，不要长期持有引用。 */
    public UtilityExpandRuleTable findById(int id) {
        return snapshot.kvData.get(id);
    }

    public Map<Integer, UtilityExpandRuleTable> getKvData() {
        return Collections.unmodifiableMap(snapshot.kvData);
    }










    // ---- Exists ----

    public boolean exists(int id) {
        return snapshot.kvData.containsKey(id);
    }



    // ---- Count ----

    public int count() {
        return snapshot.kvData.size();
    }





    // ---- FindByIds (IN) ----

    public List<UtilityExpandRuleTable> findByIds(List<Integer> ids) {
        Snapshot snap = this.snapshot;
        List<UtilityExpandRuleTable> result = new ArrayList<>(ids.size());
        for (int id : ids) {
            UtilityExpandRuleTable row = snap.kvData.get(id);
            if (row != null) { result.add(row); }
        }
        return result;
    }

    // ---- RandOne ----

    public UtilityExpandRuleTable randOne() {
        Snapshot snap = this.snapshot;
        if (snap.data == null || snap.data.getDataCount() == 0) return null;
        int idx = ThreadLocalRandom.current().nextInt(snap.data.getDataCount());
        return snap.data.getData(idx);
    }

    // ---- Where / First ----

    public List<UtilityExpandRuleTable> where(Predicate<UtilityExpandRuleTable> pred) {
        Snapshot snap = this.snapshot;
        List<UtilityExpandRuleTable> result = new ArrayList<>();
        for (UtilityExpandRuleTable row : snap.data.getDataList()) {
            if (pred.test(row)) { result.add(row); }
        }
        return result;
    }

    public UtilityExpandRuleTable first(Predicate<UtilityExpandRuleTable> pred) {
        Snapshot snap = this.snapshot;
        for (UtilityExpandRuleTable row : snap.data.getDataList()) {
            if (pred.test(row)) { return row; }
        }
        return null;
    }
}