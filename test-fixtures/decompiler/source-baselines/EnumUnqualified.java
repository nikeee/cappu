import java.lang.String;
import java.lang.System;

enum EnumUnqualified {
  A,
  B,
  C;

  public static void main(String[] arg0) {
    EnumUnqualified var3;
    System.out.println(values().length);
    System.out.println(valueOf("B").ordinal());
    EnumUnqualified[] var1 = values();
    int var2 = 0;
    while (var2 < var1.length) {
      var3 = var1[var2];
      System.out.print(var3.name());
      var2++;
    }
    System.out.println();
  }
}
